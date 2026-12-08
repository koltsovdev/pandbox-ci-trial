package session

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

type confirmingImages struct {
	fixedImages
	allowed bool
	err     error
	refs    *[]artifact.Ref
}

func (c confirmingImages) ConfirmArtifactUse(_ context.Context, ref artifact.Ref) (bool, error) {
	*c.refs = append(*c.refs, ref)
	return c.allowed, c.err
}

// TestResolveSpecConfirmsTheFrozenArtifactBeforeUse checks that a stored
// session confirms its exact artifact before the runtime is used: a refusal
// fails the session without creating anything, and an unknown outcome is
// retried, never treated as a released image.
func TestResolveSpecConfirmsTheFrozenArtifactBeforeUse(t *testing.T) {
	local := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	for _, tc := range []struct {
		name    string
		allowed bool
		err     error
	}{{"refused", false, nil}, {"unknown", false, errors.New("mongo timeout")}} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
			record := Record{ID: "confirm-" + tc.name, OwnerID: "owner", IdempotencyKey: tc.name, Status: StateProvisioning, SandboxImage: local.ImageID,
				Environment: &environment.Resolution{WorkspaceImage: local.ImageID, WorkspaceBuildKey: strings.Repeat("k", 64), LocalImage: local, ArtifactGeneration: 3}, Lifecycle: NewLifecycle("confirm-"+tc.name, now), CreatedAt: now, UpdatedAt: now}
			repository.records[record.ID] = record
			runtime := &fakeRuntime{}
			var refs []artifact.Ref
			controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, confirmingImages{fixedImages: "image", allowed: tc.allowed, err: tc.err, refs: &refs}, DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			result, _ := controller.DriveAccepted(context.Background(), record.ID)
			if len(refs) == 0 || refs[0] != (artifact.Ref{BuildKey: record.Environment.WorkspaceBuildKey, Generation: 3, LocalImage: local}) {
				t.Fatalf("confirmed %+v", refs)
			}
			if len(runtime.specs) != 0 {
				t.Fatalf("the runtime was used before confirmation: %+v", runtime.specs)
			}
			if tc.err == nil && (result.Status != StateFailed || !strings.Contains(result.Failure, "released")) {
				t.Fatalf("refusal = %+v", result)
			}
			if tc.err != nil && result.Status == StateFailed {
				t.Fatalf("an unknown outcome failed the session: %+v", result)
			}
		})
	}
}
