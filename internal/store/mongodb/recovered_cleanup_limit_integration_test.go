//go:build integration

package mongodb

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type failingCleanupBuilder struct {
	toolWorkerCrashBuilder
	calls atomic.Int64
}

func (b *failingCleanupBuilder) CleanupArtifactResources(context.Context, tools.Artifact) error {
	b.calls.Add(1)
	return errors.New("docker refused cleanup")
}

// An interrupted build keeps its preparation reservation and is recovered by
// BuildOne instead of the ordinary cleanup queue. That path must apply the
// same bounded policy, end blocked and release the retained slot.
func TestRecoveredBuildCleanupIsBoundedAndReleasesTheSlot(t *testing.T) {
	t.Run("cleanup recovery selection", testCleanupRecoverySelection)
	t.Run("recovery claim fences attempt", testRecoveryClaimFencesAttempt)
	t.Run("parked managed cleanup", testParkedManagedBuildCleanup)
	s, ctx, _ := catalogIntegrationStore(t)
	a := toolWorkerCrashArtifact("recovered-cleanup-limit")
	if _, _, err := s.EnsureArtifact(ctx, a, 20); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := s.claimLegacyImageFixture(ctx, "interrupted", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim=%v %v", ok, err)
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"lease_expires_at": time.Now().Add(-time.Second), "attempt": tools.MaterializationAttempt{ID: "uncertain-solve", Dispatched: true, Claimant: claim.Claimant, Generation: claim.Generation}}}); err != nil {
		t.Fatal(err)
	}
	slot, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute)
	if err != nil || !ok || !slot.Recovery {
		t.Fatalf("recovery=%+v %v %v", slot, ok, err)
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"status": tools.ArtifactFailed, "stage": "failed", "cleanup_pending": true, "cleanup_attempts": int64(0), "updated_at": time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	if status, err := s.PreparationStatus(ctx); err != nil || status.ActiveCount != 1 {
		t.Fatalf("uncertain build lost its reservation=%+v %v", status, err)
	}
	builder := &failingCleanupBuilder{}
	worker, err := tools.NewWorker(s, []tools.ReleaseProvider{toolWorkerProvider{}}, builder, tools.WorkerConfig{PollEvery: 10 * time.Millisecond, BuildTimeout: 10 * time.Second, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 3*tools.ArtifactCleanupMaxAttempts; pass++ {
		// Model the reservation grace and the cleanup backoff elapsing.
		if _, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$set": bson.M{"preparation_slots.$[].lease_until": time.Now().Add(-time.Second)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$unset": bson.M{"cleanup_next_attempt_at": ""}}); err != nil {
			t.Fatal(err)
		}
		_ = worker.BuildOne(ctx)
		current, err := s.Artifact(ctx, a.BuildKey)
		if err != nil {
			t.Fatal(err)
		}
		if current.CleanupBlocked {
			break
		}
	}
	current, err := s.Artifact(ctx, a.BuildKey)
	if err != nil || !current.CleanupBlocked || current.CleanupPending || current.CleanupFailure == "" {
		t.Fatalf("recovered cleanup did not end blocked: %+v %v", current, err)
	}
	if calls := builder.calls.Load(); calls != tools.ArtifactCleanupMaxAttempts {
		t.Fatalf("cleanup calls=%d want %d", calls, tools.ArtifactCleanupMaxAttempts)
	}
	if status, err := s.PreparationStatus(ctx); err != nil || status.ActiveCount != 0 {
		t.Fatalf("blocked cleanup kept the retained preparation slot=%+v %v", status, err)
	}
}

type managedDrainCleanupFixture struct {
	recoveryClaimBuilder
	calls int
	drain func(tools.Artifact) error
}

func (b *managedDrainCleanupFixture) CleanupArtifactResources(_ context.Context, a tools.Artifact) error {
	b.calls++
	return b.drain(a)
}

func testParkedManagedBuildCleanup(t *testing.T) {
	for _, retained := range []bool{true, false} {
		name := "without retained slot"
		if retained {
			name = "retained build slot"
		}
		t.Run(name, func(t *testing.T) {
			s, ctx, _ := catalogIntegrationStore(t)
			slot := seedDispatchedRecovery(t, ctx, s, tools.ArtifactFailed, true)
			now := time.Now().UTC()
			attempt := tools.MaterializationAttempt{
				ID: strings.Repeat("a", 64), Locator: "pandbox-artifact:" + strings.Repeat("a", 64),
				BuilderContainerID: strings.Repeat("b", 64), EngineID: "incident-engine",
				Dispatched: true, Claimant: slot.WorkerID, Generation: slot.Generation,
			}
			collection := s.database.Collection(ToolArtifactsCollection)
			set := func(fields bson.M) {
				t.Helper()
				if _, err := collection.UpdateByID(ctx, slot.BuildKey, bson.M{"$set": fields}); err != nil {
					t.Fatal(err)
				}
			}
			set(bson.M{"attempt": attempt, "updated_at": now, "cycle_deadline": now.Add(-time.Second),
				"cleanup_attempts": int64(1), "cleanup_next_attempt_at": now.Add(tools.ArtifactCycleBudget),
				"cleanup_failure": "interrupted build outcome remains uncertain; late image cleanup is pending"})
			if retained {
				seedRecoverySlots(t, ctx, s, slot)
			}
			builder := &managedDrainCleanupFixture{}
			builder.drain = func(a tools.Artifact) error {
				if a.Generation != slot.Generation || a.Attempt == nil || *a.Attempt != attempt ||
					a.Status != tools.ArtifactFailed || !a.CleanupPending {
					t.Fatalf("cleanup did not hold the seeded failed generation: %+v", a)
				}
				if builder.calls == 1 {
					return &tools.CleanupPendingError{Until: time.Now(), Err: errors.New(tools.ManagedCleanupDrainUnconfirmed)}
				}
				return nil
			}
			worker, err := tools.NewWorker(s, []tools.ReleaseProvider{toolWorkerProvider{}}, builder, tools.WorkerConfig{
				PollEvery: 10 * time.Millisecond, BuildTimeout: 10 * time.Second, Lease: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			step := worker.MaintainArtifacts
			if retained {
				step = worker.BuildOne
			}
			_ = step(ctx)
			waiting, err := s.Artifact(ctx, slot.BuildKey)
			if err != nil || builder.calls != 1 || builder.builds != 0 || !waiting.CleanupPending ||
				waiting.CleanupAttempts != 2 || waiting.CleanupNextAttemptAt == nil ||
				waiting.CleanupNextAttemptAt.After(time.Now().Add(tools.ArtifactCleanupMaxBackoff)) {
				t.Fatalf("parked work did not receive the exact check and bounded backoff: %+v calls=%d builds=%d err=%v",
					waiting, builder.calls, builder.builds, err)
			}
			expireReservation := func() {
				t.Helper()
				if _, err := s.database.Collection(ToolWorkerStateCollection).UpdateByID(ctx, tools.WorkerStateID,
					bson.M{"$set": bson.M{"preparation_slots.$[].lease_until": now.Add(-time.Second)}}); err != nil {
					t.Fatal(err)
				}
			}
			expireReservation()
			_ = step(ctx)
			if builder.calls != 1 || builder.builds != 0 {
				t.Fatalf("cleanup ignored backoff: calls=%d builds=%d", builder.calls, builder.builds)
			}
			expireReservation()
			set(bson.M{"cleanup_next_attempt_at": now.Add(-time.Second)})
			if err := step(ctx); err != nil {
				t.Fatal(err)
			}
			closed, err := s.Artifact(ctx, slot.BuildKey)
			if err != nil || builder.calls != 2 || builder.builds != 0 || closed.CleanupPending ||
				closed.Generation != slot.Generation || closed.Status != tools.ArtifactFailed || closed.Attempt == nil || !closed.Attempt.Finished {
				t.Fatalf("proven drain failed to close the same generation: %+v calls=%d builds=%d err=%v",
					closed, builder.calls, builder.builds, err)
			}
			if status, err := s.PreparationStatus(ctx); err != nil || status.ActiveCount != 0 {
				t.Fatalf("drained failed build held the slot: %+v %v", status, err)
			}
		})
	}
}
