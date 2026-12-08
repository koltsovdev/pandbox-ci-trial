//go:build integration

package mongodb

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"github.com/koltsovdev/pandbox/internal/session"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAutomaticProjectPreparationDurableAttemptAndDeletionCAS(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("Mongo integration is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	isolated, database := isolatedIntegrationURI(t, uri)
	t.Cleanup(func() { dropIntegrationDatabase(t, isolated, database) })
	store, err := Open(ctx, isolated)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(ctx)
	now := time.Now().UTC().Truncate(time.Millisecond)
	deadline := now.Add(projectsetup.AttemptBudget)
	record := session.Record{ID: "prepared-project", OwnerID: "owner-a", Capabilities: []string{}, IdempotencyKey: "prepared-project", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("prepared-project", now), CreatedAt: now, UpdatedAt: now}
	record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{Spec: projectsetup.Spec{Mode: "auto"}, Inputs: projectsetup.Inputs{Action: "npm_ci", Commit: strings.Repeat("a", 40), WorkingDirectory: "/workspace/repo"}, State: "running", Phase: "accepted", Generation: 1, OperationID: "project-1", ExecutionID: "project-prepared-project-1", Fingerprint: strings.Repeat("b", 64), StartedAt: &now, Deadline: &deadline, ContextPayload: []byte("frozen context"), ContextRevision: 1}
	if outcome, e := store.InsertSessionIntent(ctx, record, 0); e != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, e)
	}
	accepted, outcome, e := store.ClaimSessionLifecycle(ctx, record.ID, 1, 7, now)
	if e != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, e)
	}
	reopened, e := Open(ctx, isolated)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close(ctx)
	recovered, e := reopened.SessionByID(ctx, record.ID)
	if e != nil || recovered.Lifecycle.ProjectPreparation.ExecutionID != record.Lifecycle.ProjectPreparation.ExecutionID || !recovered.Lifecycle.ProjectPreparation.Deadline.Equal(deadline) || string(recovered.Lifecycle.ProjectPreparation.ContextPayload) != "frozen context" {
		t.Fatal("durable attempt did not survive reopen", recovered, e)
	}
	deletion := accepted.Lifecycle.Clone()
	deletion.PendingDelete = &session.DeleteIntent{OperationID: "delete-project", Force: true}
	_, outcome, e = store.CommitSessionLifecycle(ctx, accepted.ID, accepted.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: deletion}, now)
	if e != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, e)
	}
	late := accepted.Lifecycle.Clone()
	late.ProjectPreparation.State = "succeeded"
	_, outcome, e = store.CommitSessionLifecycle(ctx, accepted.ID, accepted.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: late}, now)
	if e != nil || outcome != session.LifecycleConflict {
		t.Fatal("late setup result crossed deletion CAS", outcome, e)
	}
	t.Log("PANDBOX_PROJECT_SETUP_MONGO_RECEIPT automatic_root=confirmed durable_attempt=preserved late_success=fenced")
}
