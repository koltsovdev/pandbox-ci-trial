//go:build integration

package mongodb

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestExecutionDeadlineAndObservationSurviveMongoReconnect(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI unavailable")
	}
	uri, database := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close(context.Background()) }()
	if err = store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	accepted := time.Now().UTC().Truncate(time.Millisecond)
	deadline := accepted.Add(time.Hour)
	sandbox := session.Record{ID: "liveness", OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: "liveness", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateReady, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("liveness", accepted), ContainerID: "container", RuntimeIncarnation: "incarnation", RuntimeReachable: true, CreatedAt: accepted, UpdatedAt: accepted}
	if _, outcome, err := store.InsertSessionIntentRecord(ctx, sandbox, 0); err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	record := execution.Record{ID: "turn", OwnerID: "owner", SessionID: sandbox.ID, IdempotencyKey: "frozen", SpecFingerprint: strings.Repeat("b", 64), Status: execution.StateRunning, Argv: []string{"sleep", "30"}, Environment: []string{}, WorkingDir: "/workspace/repo", AcceptedAt: &accepted, DeadlineAt: &deadline, PolicyRevision: "interactive-v1", RuntimeIncarnation: sandbox.RuntimeIncarnation, CreatedAt: accepted}
	if inserted, err := store.InsertExecution(ctx, record); err != nil || !inserted {
		t.Fatal(inserted, err)
	}
	expected := sandbox.RuntimeIdentity()
	pendingSince := accepted.Add(-time.Minute)
	observation := &appRuntime.ExecutionObservation{ExecutionID: record.ID, State: "no_recent_progress", LastProgressAt: &accepted, PendingBoundary: "provider_outer_cell_pending", PendingSince: &pendingSince, PendingOperations: []appRuntime.PendingOperation{{Boundary: "provider_outer_cell_pending", StartedAt: pendingSince}}, DiagnosticID: "incident"}
	if applied, err := store.SetRuntimeExecutionObservationProjection(ctx, sandbox.ID, expected, 1, observation, accepted); err != nil || !applied {
		t.Fatal(applied, err)
	}
	first, err := store.SessionByID(ctx, sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := store.SetRuntimeExecutionObservationProjection(ctx, sandbox.ID, expected, 1, observation, accepted.Add(time.Second)); err != nil || !applied {
		t.Fatal(applied, err)
	}
	same, err := store.SessionByID(ctx, sandbox.ID)
	if err != nil || same.ViewRevision != first.ViewRevision {
		t.Fatal("unchanged observation churned projection", err)
	}
	stale := expected
	stale.RuntimeIncarnation = "previous-incarnation"
	if applied, err := store.SetRuntimeExecutionObservationProjection(ctx, sandbox.ID, stale, 0, nil, accepted); err != nil || applied {
		t.Fatal("stale incarnation changed observation", applied, err)
	}
	observation.State = "termination_unconfirmed"
	if _, err := store.SetRuntimeExecutionObservationProjection(ctx, sandbox.ID, expected, 1, observation, accepted.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err = Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := store.ExecutionByIdempotencyKey(ctx, sandbox.ID, "frozen")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.ID != record.ID || frozen.DeadlineAt == nil || !frozen.DeadlineAt.Equal(deadline) || frozen.AcceptedAt == nil || !frozen.AcceptedAt.Equal(accepted) || frozen.PolicyRevision != "interactive-v1" {
		t.Fatal("frozen deadline changed across reconnect", frozen)
	}
	restored, err := store.SessionByID(ctx, sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.ExecutionObservation == nil || restored.ExecutionObservation.State != "termination_unconfirmed" || restored.ExecutionObservation.DiagnosticID != "incident" || restored.ExecutionObservation.PendingSince == nil || !restored.ExecutionObservation.PendingSince.Equal(pendingSince) || len(restored.ExecutionObservation.PendingOperations) != 1 || !restored.ExecutionObservation.PendingOperations[0].StartedAt.Equal(pendingSince) || restored.ViewRevision != first.ViewRevision+1 {
		t.Fatal("diagnostic projection lost or revision incorrect", restored.ExecutionObservation, restored.ViewRevision, first.ViewRevision)
	}
}

// The runtime's code of a start it rejected for capacity is stored beside
// the text: the conversation repeats only such a start.
func TestRuntimeCapacityRejectionCodeSurvivesMongo(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI unavailable")
	}
	uri, database := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close(context.Background()) }()
	if err = store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := execution.Record{ID: "rejected", OwnerID: "owner", SessionID: "sandbox", IdempotencyKey: "pair-start", SpecFingerprint: strings.Repeat("b", 64), Status: execution.StateDispatching, Argv: []string{"claude"}, Environment: []string{}, WorkingDir: "/workspace/repo", CreatedAt: now}
	if inserted, err := store.InsertExecution(ctx, record); err != nil || !inserted {
		t.Fatal(inserted, err)
	}
	if updated, err := store.UpdateExecution(ctx, record.ID, execution.StateDispatching, execution.StateFailed, map[string]any{
		"reason": "start_rejected", "start_rejection_code": "resource_capacity_exhausted", "failure": "Sandbox process-owner capacity is exhausted", "finished_at": now, "output_complete": true,
	}); err != nil || !updated {
		t.Fatal(updated, err)
	}
	// A later update by a release that does not know the field (a $set of
	// its own fields) keeps it.
	if updated, err := store.UpdateExecution(ctx, record.ID, execution.StateFailed, execution.StateFailed, map[string]any{"resource_state": "drained"}); err != nil || !updated {
		t.Fatal(updated, err)
	}
	stored, err := store.ExecutionByID(ctx, record.ID)
	if err != nil || stored.StartRejectionCode != "resource_capacity_exhausted" || !stored.RuntimeCapacityRejected() || stored.ResourceState != "drained" {
		t.Fatalf("stored %+v, %v", stored, err)
	}
}
