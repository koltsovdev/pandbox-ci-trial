package session

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/recap"
)

type recapDefaultSessions struct {
	*sessionRepo
	enabled bool
	loads   int
}

func (r *recapDefaultSessions) LoadRecapDefault(context.Context, string) (recap.Setting, error) {
	r.loads++
	return recap.Setting{Enabled: r.enabled}, nil
}

func TestSessionRecapDefaultFreezesBeforeReplay(t *testing.T) {
	repo := &recapDefaultSessions{sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}}
	svc, err := NewService(repo, &fakeRuntime{repository: repo.sessionRepo}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	base := CreateRequest{OwnerID: "owner", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, IdempotencyKey: "headless", LaunchMode: LaunchHeadless}
	first, err := svc.Create(t.Context(), base)
	if err != nil || first.RecapEnabled == nil || *first.RecapEnabled {
		t.Fatalf("first headless create = %v, %v", first.RecapEnabled, err)
	}
	repo.enabled = true
	replay, err := svc.Create(t.Context(), base)
	if err != nil || replay.ID != first.ID || replay.RecapEnabled == nil || *replay.RecapEnabled || repo.loads != 1 {
		t.Fatalf("headless replay = %v, %v, %d reads", replay.RecapEnabled, err, repo.loads)
	}
	off := false
	base.RecapEnabled = &off
	if _, err := svc.Create(t.Context(), base); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("explicit false changed the original fingerprint: %v", err)
	}
	base.IdempotencyKey = "explicit"
	explicit, err := svc.Create(t.Context(), base)
	if err != nil || explicit.RecapEnabled == nil || *explicit.RecapEnabled || repo.loads != 1 {
		t.Fatalf("explicit preference = %v, %v, %d reads", explicit.RecapEnabled, err, repo.loads)
	}

	base.IdempotencyKey, base.LaunchMode, base.RecapEnabled = "initial", LaunchInteractive, nil
	setTestReadyProfile(repo.sessionRepo, environment.Tool{ID: "codex", Version: "0.153.1"})
	base.InitialTerminal = &InitialTerminalIntent{OperationID: "tab", Title: "Codex", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace"}
	interactive, err := svc.Create(t.Context(), base)
	if err != nil || interactive.InitialTerminal == nil || !recap.Enabled(interactive.InitialTerminal.FrozenRecapEnabled) ||
		interactive.InitialTerminal.FrozenRecapEnabled == nil || interactive.InitialTerminal.RecapEnabled != nil {
		t.Fatalf("created initial intent = %+v, %v", interactive.InitialTerminal, err)
	}
	repo.enabled = false
	replay, err = svc.Create(t.Context(), base)
	if err != nil || replay.ID != interactive.ID || replay.InitialTerminal == nil || replay.InitialTerminal.FrozenRecapEnabled == nil ||
		!*replay.InitialTerminal.FrozenRecapEnabled || repo.loads != 2 {
		t.Fatalf("frozen initial intent = %+v, %v, %d reads", replay.InitialTerminal, err, repo.loads)
	}
}
