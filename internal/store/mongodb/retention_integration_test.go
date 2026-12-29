//go:build integration

package mongodb

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestIncompatibleRetentionDurableCASNamespaceAndStartupInventory(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI required")
	}
	uri, db := isolatedIntegrationURI(t, uri)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, db) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	now := time.Now().UTC()
	input := session.Record{ID: "retained", OwnerID: "owner", IdempotencyKey: "retained", RequestFingerprint: strings.Repeat("a", 64), Capabilities: []string{}, Tools: []session.Tool{}, Status: session.StateFailed, ContainerID: "workspace-id", SandboxImage: "sha256:base", CreatedAt: now, UpdatedAt: now, Lifecycle: session.NewLifecycle("retained", now)}
	input.Lifecycle.NextAttemptAt = nil
	input.Lifecycle.Provision.Spec.Fingerprint = strings.Repeat("b", 64)
	input.Lifecycle.Provision.Spec.BaseImage = input.SandboxImage
	rec, outcome, err := store.InsertSessionIntentRecord(ctx, input, 0)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert=%s %v", outcome, err)
	}
	rows, err := store.ListRecoverableSessions(ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != rec.ID {
		t.Fatalf("startup inventory=%+v %v", rows, err)
	}
	rec, outcome, err = store.ClaimSessionLifecycle(ctx, rec.ID, rec.Lifecycle.Revision, 7, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(err, outcome)
	}
	l := rec.Lifecycle.Clone()
	l.Incompatibility = &session.IncompatibilityLifecycle{Runtime: *appRuntime.RuntimeCompatibility(appRuntime.AgentProtocolV1, "8"), DetectedAt: now, Step: session.StepStopWorkspace}
	state := session.StateIncompatible
	reachable := false
	rec, outcome, err = store.CommitSessionLifecycle(ctx, rec.ID, rec.Lifecycle.Revision, 7, "", session.LifecyclePatch{Status: &state, RuntimeReachable: &reachable, Lifecycle: l}, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("retention schema=%s %v", outcome, err)
	}
	savedSlot, savedName := *rec.NamespaceSlot, rec.DisplayIdentity.Name
	reconnected, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close(context.Background())
	back, err := reconnected.SessionByID(ctx, rec.ID)
	if err != nil || back.PublicIncompatibility().Runtime.Contract != "8" || back.PublicIncompatibility().Stage != "stopping" || *back.NamespaceSlot != savedSlot || back.DisplayIdentity.Name != savedName {
		t.Fatalf("readback=%+v %v", back, err)
	}
	other := input
	other.ID = "fresh"
	other.IdempotencyKey = "fresh"
	other.ContainerID = ""
	other.Status = session.StateProvisioning
	other.Lifecycle = session.NewLifecycle(other.ID, now)
	next, outcome, err := store.InsertSessionIntentRecord(ctx, other, 0)
	if err != nil || outcome != session.LifecycleApplied || *next.NamespaceSlot == savedSlot || next.DisplayIdentity.Name == savedName {
		t.Fatalf("retention released identity=%+v %s %v", next, outcome, err)
	}
	if outcome, err := store.RequestSessionDeletion(ctx, rec.ID, "no-confirmation", session.DeleteOptions{Force: false}, now); err != nil || outcome != session.LifecycleForceRequired {
		t.Fatalf("nonforce=%s %v", outcome, err)
	}
	if outcome, err := store.RequestSessionDeletion(ctx, rec.ID, "confirmed-delete", session.DeleteOptions{Force: true}, now); err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	stale := rec.Lifecycle.Clone()
	stale.Incompatibility.StoppedAt = &now
	stale.Incompatibility.WorkspaceStoppedAt = &now
	stale.Incompatibility.Step = session.StepComplete
	if _, outcome, err := store.CommitSessionLifecycle(ctx, rec.ID, rec.Lifecycle.Revision, 7, "", session.LifecyclePatch{Status: &state, Lifecycle: stale}, now); err != nil || outcome != session.LifecycleConflict {
		t.Fatalf("stale stop overwrote delete: %s %v", outcome, err)
	}
	current, _ := store.SessionByID(ctx, rec.ID)
	if current.Lifecycle.PendingDelete == nil {
		t.Fatal("delete lost")
	}
	if _, outcome, err := store.ClaimSessionLifecycle(ctx, rec.ID, current.Lifecycle.Revision, 6, now); err != nil || outcome != session.LifecycleConflict {
		t.Fatalf("stale manager=%s %v", outcome, err)
	}
	deleted := session.StateDeleted
	finished := current.Lifecycle.Clone()
	finished.PendingDelete = nil
	finished.LastDeleteResult = &session.DeleteResult{OperationID: "confirmed-delete", Outcome: "deleted", CompletedAt: now}
	rec, outcome, err = store.CommitSessionLifecycle(ctx, rec.ID, current.Lifecycle.Revision, 7, "confirmed-delete", session.LifecyclePatch{Status: &deleted, ReleaseNamespace: true, Lifecycle: finished}, now)
	if err != nil || outcome != session.LifecycleApplied || rec.NamespaceSlot != nil {
		t.Fatalf("delete slot=%+v %s %v", rec, outcome, err)
	}
	other.ID = "after-delete"
	other.IdempotencyKey = other.ID
	other.Lifecycle = session.NewLifecycle(other.ID, now)
	after, outcome, err := store.InsertSessionIntentRecord(ctx, other, 0)
	if err != nil || outcome != session.LifecycleApplied || *after.NamespaceSlot != savedSlot {
		t.Fatalf("slot not reused=%+v %s %v", after, outcome, err)
	}
}
