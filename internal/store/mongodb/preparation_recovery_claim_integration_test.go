//go:build integration

package mongodb

import (
	"context"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func seedDispatchedRecovery(t *testing.T, ctx context.Context, s *Store, status string, cleanupPending bool) tools.PreparationSlot {
	t.Helper()
	if err := s.ensurePreparationPool(ctx); err != nil {
		t.Fatal(err)
	}
	a := toolWorkerCrashArtifact("dispatched-recovery")
	if _, _, err := s.EnsureArtifact(ctx, a, 20); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Add(-time.Second)
	slot := tools.PreparationSlot{OperationID: "expired-solve", WorkerID: "old-worker", Generation: 1, BuildKey: a.BuildKey, Kind: "build", Stage: "recovering", LeaseUntil: expired}
	attempt := tools.MaterializationAttempt{ID: "dispatched-attempt", Claimant: slot.WorkerID, Generation: slot.Generation, Dispatched: true}
	fields := bson.M{"status": status, "generation": slot.Generation, "attempt": attempt, "updated_at": expired.Add(-tools.ArtifactRetryCooldown)}
	if status == tools.ArtifactBuilding {
		fields["claimant"], fields["lease_expires_at"] = slot.WorkerID, expired
	}
	if cleanupPending {
		fields["cleanup_pending"] = true
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": fields}); err != nil {
		t.Fatal(err)
	}
	return slot
}

func seedRecoverySlots(t *testing.T, ctx context.Context, s *Store, slots ...tools.PreparationSlot) {
	t.Helper()
	pool, err := s.readPreparationPool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.savePreparationSlots(ctx, pool, slots, ""); err != nil || !ok {
		t.Fatalf("seed preparation slots: %v %v", ok, err)
	}
}

func testCleanupRecoverySelection(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	cleanup := seedDispatchedRecovery(t, ctx, s, tools.ArtifactFailed, true)
	fresh := tools.PreparationSlot{OperationID: "fresh", WorkerID: "old-worker", BuildKey: "fresh", Kind: "build", LeaseUntil: cleanup.LeaseUntil}
	for _, slots := range [][]tools.PreparationSlot{{fresh, cleanup}, {cleanup, fresh}} {
		seedRecoverySlots(t, ctx, s, slots...)
		selected, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute)
		if err != nil || !ok || !selected.Recovery || selected.BuildKey != cleanup.BuildKey {
			t.Fatalf("must recover pending cleanup before fresh Solve: slot=%+v admitted=%v err=%v", selected, ok, err)
		}
	}
	live := tools.PreparationSlot{OperationID: "live", WorkerID: "other-worker", Kind: "profile", LeaseUntil: time.Now().Add(time.Minute)}
	for _, status := range []string{tools.ArtifactFailed, tools.ArtifactReady} {
		t.Run(status+" cannot bypass capacity", func(t *testing.T) {
			if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": cleanup.BuildKey}, bson.M{"$set": bson.M{"status": status}, "$unset": bson.M{"cleanup_pending": ""}}); err != nil {
				t.Fatal(err)
			}
			seedRecoverySlots(t, ctx, s, live, cleanup)
			if selected, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute); err != nil || ok {
				t.Fatalf("%s exceeded capacity: slot=%+v admitted=%v err=%v", status, selected, ok, err)
			}
		})
	}
}

type recoveryClaimBoundaryStore struct {
	*Store
	afterAcquire func(context.Context, tools.PreparationSlot)
	beforeClaim  func(context.Context)
	claimCalled  bool
	claimed      bool
}

func (s *recoveryClaimBoundaryStore) AcquirePreparationSlot(ctx context.Context, worker string, lease time.Duration) (tools.PreparationSlot, bool, error) {
	slot, acquired, err := s.Store.AcquirePreparationSlot(ctx, worker, lease)
	if acquired && err == nil {
		s.afterAcquire(ctx, slot)
	}
	return slot, acquired, err
}

func (s *recoveryClaimBoundaryStore) ClaimArtifact(ctx context.Context, worker string, lease time.Duration) (tools.Artifact, bool, error) {
	s.beforeClaim(ctx)
	s.claimCalled = true
	a, ok, err := s.Store.ClaimArtifact(ctx, worker, lease)
	s.claimed = ok
	return a, ok, err
}

type recoveryClaimBuilder struct {
	toolWorkerCrashBuilder
	builds int
}

func (b *recoveryClaimBuilder) Build(ctx context.Context, a tools.Artifact) (string, string, error) {
	b.builds++
	return b.toolWorkerCrashBuilder.Build(ctx, a)
}

func testRecoveryClaimFencesAttempt(t *testing.T) {
	for _, retry := range []bool{true, false} {
		name, status := "finished without result", tools.ArtifactBuilding
		if retry {
			name, status = "cleanup then retry", tools.ArtifactFailed
		}
		t.Run(name, func(t *testing.T) {
			s, ctx, _ := catalogIntegrationStore(t)
			old := seedDispatchedRecovery(t, ctx, s, status, retry)
			live := tools.PreparationSlot{OperationID: "live", WorkerID: "other-worker", Kind: "profile", LeaseUntil: time.Now().Add(time.Minute)}
			seedRecoverySlots(t, ctx, s, live, old)
			boundary := &recoveryClaimBoundaryStore{Store: s}
			boundary.afterAcquire = func(ctx context.Context, slot tools.PreparationSlot) {
				if !slot.Recovery || slot.BuildKey != old.BuildKey {
					t.Fatalf("wrong recovery target: %+v", slot)
				}
				if retry {
					if ok, err := s.CompleteArtifactCleanup(ctx, old.BuildKey, old.Generation); err != nil || !ok {
						t.Fatalf("cleanup: %v %v", ok, err)
					}
					// Seed the result of a predecessor Retry between observation
					// and claim. The candidate must never take that fresh work.
					if _, err := s.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, old.BuildKey,
						bson.M{"$set": bson.M{"status": tools.ArtifactQueued, "stage": "waiting_for_builder"},
							"$unset": bson.M{"attempt": ""}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			boundary.beforeClaim = func(ctx context.Context) {
				if !retry {
					if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": old.BuildKey}, bson.M{"$set": bson.M{"attempt.finished": true}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			builder := &recoveryClaimBuilder{}
			worker := newToolWorkerForCrashTest(t, boundary, builder)
			err := worker.BuildOne(ctx)
			if err != nil || !boundary.claimCalled || boundary.claimed || builder.builds != 0 {
				t.Fatalf("must refuse stale recovery: claim called=%v admitted=%v builds=%d err=%v", boundary.claimCalled, boundary.claimed, builder.builds, err)
			}
			pool, err := s.readPreparationPool(ctx)
			if err != nil || len(pool.Slots) != 1 || pool.Slots[0].OperationID != live.OperationID {
				t.Fatalf("rejected claim retained its reservation: %+v %v", pool.Slots, err)
			}
		})
	}
}
