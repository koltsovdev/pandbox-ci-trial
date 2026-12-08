package execution

import (
	"context"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestRetentionExecutionCapacityRequiresDurableStopAndPersistence(t *testing.T) {
	rt := newAgentExecutionRuntime()
	job := checkpointJob("retained-job", StateRunning)
	job.RuntimeIncarnation = "incarnation"
	base := checkpointRecords(job)
	repo := &transientMonitorRepository{executionRepo: base}
	service, sr := checkpointService(t, rt, repo, 1)
	service.restoreReservation(job.ID, job.SessionID)
	sandbox := sr.record
	sandbox.Status = session.StateIncompatible
	sandbox.RuntimeReachable = false
	sandbox.Lifecycle = session.NewLifecycle(sandbox.ID, time.Now())
	sandbox.Lifecycle.Incompatibility = &session.IncompatibilityLifecycle{Step: session.StepStopWorkspace}
	failed := sandbox
	failed.Status = session.StateFailed
	failed.CleanupPending = true
	failed.Lifecycle.Incompatibility = nil
	sr.record = failed
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverSession(t.Context(), failed); err != nil {
		t.Fatal(err)
	}
	before, _ := base.ExecutionByID(t.Context(), job.ID)
	if before.Status != StateRunning {
		t.Fatal("old failed record released execution before lifecycle observation")
	}
	sr.record = sandbox
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	if outstanding != 1 {
		t.Fatal("released before stop proof")
	}
	now := time.Now()
	sandbox.Lifecycle.Incompatibility.WorkspaceStoppedAt = &now
	sr.record = sandbox
	repo.failTerminalUpdate.Store(true)
	if err := service.RecoverSession(t.Context(), sandbox); err == nil {
		t.Fatal("lost persistence failure")
	}
	service.mu.Lock()
	outstanding = service.outstanding
	service.mu.Unlock()
	if outstanding != 1 {
		t.Fatal("failed persistence released capacity")
	}
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	got, _ := base.ExecutionByID(t.Context(), job.ID)
	service.mu.Lock()
	outstanding = service.outstanding
	service.mu.Unlock()
	if got.Status != StateLost || outstanding != 0 || got.ExitCode != nil {
		t.Fatalf("completion=%+v outstanding=%d", got, outstanding)
	}
	// Admission of a current sandbox uses the released real reservation, without
	// changing the capacity limit or reconstructing a second service.
	sr.record = agentSessionRecord()
	fresh, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "fresh", Argv: []string{"true"}})
	if err != nil {
		t.Fatalf("new compatible execution: %v", err)
	}
	if fresh.ID == job.ID {
		t.Fatal("reused old identity")
	}
}
