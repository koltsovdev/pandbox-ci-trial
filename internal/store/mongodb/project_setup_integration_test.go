//go:build integration

package mongodb

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"github.com/koltsovdev/pandbox/internal/session"
	"os"
	"strings"
	"sync"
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

func TestCancelCreationCompetesWithFirstWorkReady(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	insert := func(id string, tracked bool) session.Record {
		t.Helper()
		record := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id,
			RequestFingerprint: strings.Repeat("a", 64), Status: session.StateReady, SandboxImage: "sha256:base",
			RuntimeReachable: true, Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
		if tracked {
			record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{Spec: projectsetup.Spec{Mode: "auto"}, State: "pending", Generation: 1}
		}
		if out, err := store.InsertSessionIntent(ctx, record, 0); out != session.LifecycleApplied || err != nil {
			t.Fatal(out, err)
		}
		claimed, out, err := store.ClaimSessionLifecycle(ctx, id, record.Lifecycle.Revision, 7, now)
		if err != nil || out != session.LifecycleApplied {
			t.Fatal(out, err)
		}
		return claimed
	}
	cancel := func(id string) (session.LifecycleWriteOutcome, error) {
		return store.RequestSessionDeletion(ctx, id, "delete", session.DeleteOptions{CancelCreation: true}, now)
	}
	legacy := insert("legacy", false)
	if _, err := cancel(legacy.ID); !errors.Is(err, session.ErrCreationAlreadyReady) {
		t.Fatal(err)
	}

	r := insert("race", true)
	l := r.Lifecycle.Clone()
	l.ProjectPreparation.State = "succeeded"
	start := make(chan struct{})
	var wg sync.WaitGroup
	var ready, canceled session.LifecycleWriteOutcome
	var readyErr, cancelErr error
	wg.Go(func() {
		<-start
		_, ready, readyErr = store.CommitSessionLifecycle(ctx, r.ID, r.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: l, FirstWorkReadyAt: &now}, now)
	})
	wg.Go(func() { <-start; canceled, cancelErr = cancel(r.ID) })
	close(start)
	wg.Wait()
	current, err := store.SessionByID(ctx, r.ID)
	if err != nil || readyErr != nil {
		t.Fatal(err, readyErr)
	}
	switch {
	case ready == session.LifecycleApplied && errors.Is(cancelErr, session.ErrCreationAlreadyReady):
		if current.FirstWorkReadyAt == nil || current.Lifecycle.PendingDelete != nil {
			t.Fatal("ready sandbox marked for deletion")
		}
	case ready == session.LifecycleConflict && canceled == session.LifecycleApplied && cancelErr == nil:
		if current.FirstWorkReadyAt != nil || current.Lifecycle.PendingDelete == nil || !current.Lifecycle.PendingDelete.Force {
			t.Fatal("cancellation did not fence readiness")
		}
	default:
		t.Fatalf("ready %s, cancel %s %v", ready, canceled, cancelErr)
	}

	// A stale cancellation must not strengthen a normal close, either.
	r = insert("closing", true)
	l = r.Lifecycle.Clone()
	l.Delete = &session.DeleteLifecycle{OperationID: "delete", Step: session.StepInspectClose}
	_, out, err := store.CommitSessionLifecycle(ctx, r.ID, r.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: l, FirstWorkReadyAt: &now}, now)
	if out != session.LifecycleApplied || err != nil {
		t.Fatal(out, err)
	}
	if _, err := cancel(r.ID); !errors.Is(err, session.ErrCreationAlreadyReady) {
		t.Fatal(err)
	}
	if current, err = store.SessionByID(ctx, r.ID); err != nil || current.Lifecycle.Delete == nil || current.Lifecycle.Delete.Force {
		t.Fatalf("close was upgraded: %v %v", current.Lifecycle.Delete, err)
	}
}
