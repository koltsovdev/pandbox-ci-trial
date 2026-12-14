//go:build integration

package mongodb

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"fmt"

	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// seedLegacyPreparationLimit writes the stored state that the previous release
// produced after accepting and applying an installation setting.
func seedLegacyPreparationLimit(t *testing.T, ctx context.Context, s *Store, limit int, revision int64) {
	t.Helper()
	if err := s.ensurePreparationPool(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{
		"$set": bson.M{"preparation_concurrency": limit, "preparation_effective_concurrency": limit,
			"preparation_configured_revision": revision, "preparation_effective_revision": revision, "preparation_applied_at": time.Now().UTC()},
		"$inc": bson.M{"preparation_revision": int64(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Keep the pre-1585 initialization filter and settings read as a rollback fixture.
func restartLegacyPreparation(t *testing.T, ctx context.Context, s *Store) (preparationPool, int) {
	t.Helper()
	collection := s.database.Collection(ToolWorkerStateCollection)
	_, err := collection.UpdateOne(ctx,
		bson.M{"_id": tools.WorkerStateID, "preparation_configured_revision": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"preparation_concurrency": 2, "preparation_effective_concurrency": 0,
			"preparation_configured_revision": int64(1), "preparation_effective_revision": int64(0),
			"preparation_revision": int64(1), "preparation_slots": bson.A{}}})
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Pool        preparationPool `bson:",inline"`
		Concurrency int             `bson:"preparation_concurrency"`
	}
	if err := collection.FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	return legacy.Pool, legacy.Concurrency
}

func legacyLeasePreparation(t *testing.T, ctx context.Context, s *Store, owner string) tools.PreparationSlot {
	t.Helper()
	pool, limit := restartLegacyPreparation(t, ctx, s)
	// This fixture has only live reservations, so the old admission gate
	// compares their count to its persisted Concurrent builds setting.
	if len(pool.Slots) >= limit {
		t.Fatalf("legacy capacity = %d/%d", len(pool.Slots), limit)
	}
	now := time.Now().UTC()
	slot := tools.PreparationSlot{OperationID: owner, WorkerID: owner, Kind: "dispatch", Stage: "claiming", StartedAt: now, LeaseUntil: now.Add(time.Minute)}
	saved, err := s.savePreparationSlots(ctx, pool, append(pool.Slots, slot), "")
	if err != nil || !saved {
		t.Fatalf("legacy reservation: %t %v", saved, err)
	}
	return slot
}

func TestPreparationPoolFixedGlobalDrainAndRollback(t *testing.T) {
	for _, limit := range []int{2, 5} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) { testPreparationPoolDrainAndRollback(t, limit) })
	}
}

func testPreparationPoolDrainAndRollback(t *testing.T, limit int) {
	t.Helper()
	s, ctx, uri := catalogIntegrationStore(t)
	seedLegacyPreparationLimit(t, ctx, s, limit, 9)
	if err := s.RecordWorkerState(ctx, tools.WorkerState{InstanceID: "worker", ConfigurationFingerprint: strings.Repeat("a", 64), Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	var slots []tools.PreparationSlot
	for i := range limit {
		slots = append(slots, legacyLeasePreparation(t, ctx, s, fmt.Sprintf("legacy-%d", i)))
	}
	other, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	status, err := other.PreparationStatus(ctx)
	if err != nil || status.ConfiguredConcurrency != 1 || status.EffectiveConcurrency != limit ||
		status.ConfiguredRevision != 9 || status.AvailableCount != nil || status.ActiveCount != limit {
		t.Fatalf("before fixed limit observation: %+v %v", status, err)
	}
	if err := other.ObservePreparationCapacity(ctx); err != nil {
		t.Fatal(err)
	}
	for len(slots) > 0 {
		status, err = other.PreparationStatus(ctx)
		if err != nil || status.ConfiguredConcurrency != 1 || status.EffectiveConcurrency != 1 ||
			status.ConfiguredRevision != 9 || status.EffectiveRevision != 9 ||
			status.AvailableCount == nil || *status.AvailableCount != 0 || status.ActiveCount != len(slots) {
			t.Fatalf("draining earlier work: %+v %v", status, err)
		}
		if _, ok, err := other.AcquirePreparationSlot(ctx, "contender", time.Minute); err != nil || ok {
			t.Fatalf("admission during drain: %t %v", ok, err)
		}
		if err := other.ReleasePreparationSlot(ctx, slots[0]); err != nil {
			t.Fatal(err)
		}
		slots = slots[1:]
	}
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			client := s
			if i%2 == 0 {
				client = other
			}
			_, ok, err := client.AcquirePreparationSlot(ctx, fmt.Sprint(i), time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	if got := admitted.Load(); got != 1 {
		t.Fatalf("after draining earlier slots, admitted %d new leases", got)
	}
	old, restored := restartLegacyPreparation(t, ctx, other)
	if restored != limit || old.ConfiguredRevision != 9 || len(old.Slots) != 1 {
		t.Fatalf("rollback lost previous limit, revision or slots: limit=%d pool=%+v", restored, old)
	}
	for i := range limit - 1 {
		legacyLeasePreparation(t, ctx, other, fmt.Sprintf("rollback-%d", i))
	}
	old, restored = restartLegacyPreparation(t, ctx, other)
	if len(old.Slots) != limit || restored != limit {
		t.Fatalf("the old gate did not return to %d: limit=%d pool=%+v", limit, restored, old)
	}
}

func TestPreparationPoolFreshInitializationSurvivesRollback(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	if status, err := s.PreparationStatus(ctx); err != nil || status.ConfiguredRevision != 1 ||
		status.ConfiguredConcurrency != 1 || status.EffectiveConcurrency != 0 || status.AvailableCount != nil {
		t.Fatalf("fresh projection: %+v %v", status, err)
	}
	slot, ok, err := s.AcquirePreparationSlot(ctx, "new-worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("fresh reservation: %t %v", ok, err)
	}
	before, err := s.readPreparationPool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old, limit := restartLegacyPreparation(t, ctx, s)
	if limit != 2 || old.ConfiguredRevision != 1 || old.Revision != before.Revision ||
		len(old.Slots) != 1 || old.Slots[0].OperationID != slot.OperationID {
		t.Fatalf("old initialization reset the existing reservation: limit=%d pool=%+v", limit, old)
	}
	legacyLeasePreparation(t, ctx, s, "rollback")
	if _, ok, err := s.AcquirePreparationSlot(ctx, "return-to-current", time.Minute); err != nil || ok {
		t.Fatalf("existing slots did not consume capacity: admitted=%t %v", ok, err)
	}
}

func TestPreparationPoolAdoptsOldClaimAndRetainsUnknownSolve(t *testing.T) {
	t.Run("queued after dependency deferral", testPreparationPoolRecoversDeferredSolveBeforeNewSolve)
	s, ctx, _ := catalogIntegrationStore(t)
	seedLegacyPreparationLimit(t, ctx, s, 5, 7)
	for _, owner := range []string{"busy-1", "busy-2", "busy-3"} {
		legacyLeasePreparation(t, ctx, s, owner)
	}
	a := toolWorkerCrashArtifact("pool-recovery")
	if _, _, err := s.EnsureArtifact(ctx, a, 20); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := s.claimLegacyImageFixture(ctx, "old-version", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim=%v %v", ok, err)
	}
	if _, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute); err != nil || ok {
		t.Fatalf("old claim capacity=%v %v", ok, err)
	}
	expired := time.Now().Add(-time.Second)
	for _, attempt := range []tools.MaterializationAttempt{
		{ID: "before-dispatch", Claimant: claim.Claimant, Generation: claim.Generation},
		{ID: "completed-failure", Claimant: claim.Claimant, Generation: claim.Generation, Dispatched: true, Finished: true},
	} {
		if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"lease_expires_at": expired, "attempt": attempt}}); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute); err != nil || ok {
			t.Fatalf("%s could start a new Solve during drain: admitted=%t %v", attempt.ID, ok, err)
		}
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"lease_expires_at": expired, "attempt": tools.MaterializationAttempt{ID: "unknown-solve", Dispatched: true, Claimant: claim.Claimant, Generation: claim.Generation}}}); err != nil {
		t.Fatal(err)
	}
	slot, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute)
	if err != nil || !ok || !slot.Recovery || slot.BuildKey != a.BuildKey {
		t.Fatalf("recovery=%+v %v %v", slot, ok, err)
	}
	if _, ok, err := s.AcquirePreparationSlot(ctx, "racing-recovery", time.Minute); err != nil || ok {
		t.Fatalf("fresh recovery lease stolen before artifact claim: %v %v", ok, err)
	}
	if err := s.ReleasePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	status, err := s.PreparationStatus(ctx)
	if err != nil || status.ActiveCount != 4 {
		t.Fatalf("unknown solve lost capacity=%+v %v", status, err)
	}
	if recovery, ok, err := s.AcquirePreparationSlot(ctx, "neighbor", time.Minute); err != nil || ok && (!recovery.Recovery || recovery.BuildKey != a.BuildKey) {
		t.Fatalf("unknown solve reused for unrelated work=%+v %v %v", recovery, ok, err)
	} else if ok {
		slot = recovery
	}
	// A confirmed terminal cleanup makes the retained slot releasable.
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"status": tools.ArtifactFailed, "cleanup_pending": false}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	status, err = s.PreparationStatus(ctx)
	if err != nil || status.ActiveCount != 3 {
		t.Fatalf("cleanup=%+v %v", status, err)
	}
}

func testPreparationPoolRecoversDeferredSolveBeforeNewSolve(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	if err := s.ensurePreparationPool(ctx); err != nil {
		t.Fatal(err)
	}
	unresolved := toolWorkerCrashArtifact("deferred-solve")
	if _, _, err := s.EnsureArtifact(ctx, unresolved, 20); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := s.claimLegacyImageFixture(ctx, "old-worker", time.Minute)
	if err != nil || !ok || claim.BuildKey != unresolved.BuildKey {
		t.Fatalf("original claim=%+v %v %v", claim, ok, err)
	}
	artifacts := s.database.Collection(ToolArtifactsCollection)
	attempt := tools.MaterializationAttempt{ID: "deferred-solve", Claimant: claim.Claimant, Generation: claim.Generation, Dispatched: true}
	if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": claim.BuildKey}, bson.M{"$set": bson.M{"attempt": attempt}}); err != nil {
		t.Fatal(err)
	}
	// A predecessor can defer a dispatched Solve without removing its
	// attempt. The candidate must recognise that row as recovery work.
	if _, err := artifacts.UpdateByID(ctx, claim.BuildKey, bson.M{
		"$set":   bson.M{"status": tools.ArtifactQueued, "stage": "dependency_check"},
		"$unset": bson.M{"lease_expires_at": "", "claimant": ""},
	}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.Artifact(ctx, claim.BuildKey)
	if err != nil || queued.Status != tools.ArtifactQueued || queued.Attempt == nil || !queued.Attempt.Dispatched {
		t.Fatalf("deferred artifact=%+v %v", queued, err)
	}
	fresh := toolWorkerCrashArtifact("fresh-solve")
	if _, _, err := s.EnsureArtifact(ctx, fresh, 20); err != nil {
		t.Fatal(err)
	}
	pool, err := s.readPreparationPool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Add(-time.Second)
	slots := []tools.PreparationSlot{
		{OperationID: "fresh", WorkerID: "old-worker", Kind: "build", Stage: "claimed", BuildKey: fresh.BuildKey, LeaseUntil: expired},
		{OperationID: "unresolved", WorkerID: "old-worker", Kind: "build", Stage: "recovering", BuildKey: claim.BuildKey, Generation: claim.Generation, LeaseUntil: expired},
	}
	if ok, err := s.savePreparationSlots(ctx, pool, slots, ""); err != nil || !ok {
		t.Fatalf("seed expired reservations: %v %v", ok, err)
	}
	selected, ok, err := s.AcquirePreparationSlot(ctx, "replacement", time.Minute)
	if err != nil || !ok || !selected.Recovery || selected.BuildKey != claim.BuildKey {
		t.Fatalf("must recover the queued Solve ahead of a fresh Solve: slot=%+v admitted=%v err=%v", selected, ok, err)
	}
	if _, ok, err := s.AcquirePreparationSlot(ctx, "other", time.Minute); err != nil || ok {
		t.Fatalf("started fresh Solve during exact recovery: admitted=%v err=%v", ok, err)
	}
	if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": claim.BuildKey}, bson.M{"$set": bson.M{"attempt.finished": true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePreparationSlot(ctx, selected); err != nil {
		t.Fatal(err)
	}
	selected, ok, err = s.AcquirePreparationSlot(ctx, "replacement", time.Minute)
	if err != nil || !ok || !selected.Recovery || selected.BuildKey != fresh.BuildKey {
		t.Fatalf("fresh Solve should be admitted after drain: slot=%+v admitted=%v err=%v", selected, ok, err)
	}
}

type poolBlockingBuilder struct {
	toolWorkerCrashBuilder
	started chan string
	release chan struct{}
	active  atomic.Int64
	peak    atomic.Int64
}

func (b *poolBlockingBuilder) Build(ctx context.Context, a tools.Artifact) (string, string, error) {
	n := b.active.Add(1)
	defer b.active.Add(-1)
	for old := b.peak.Load(); n > old; old = b.peak.Load() {
		if b.peak.CompareAndSwap(old, n) {
			break
		}
	}
	select {
	case b.started <- a.BuildKey:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	select {
	case <-b.release:
		if a.Kind == tools.ArtifactWorkspaceEnvironment {
			image := "sha256:" + strings.Repeat("c", 64)
			profile := `{"uid":1000,"path":"/bin"}`
			verification := &tools.WorkspaceVerification{
				Image: image, Platform: a.Platform, ProfileJSON: profile,
				ProfileDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(profile))),
				Checks:        []tools.WorkspaceCheck{{ID: "process-profile", Component: "Process profile", Status: tools.CapabilityVerified}},
			}
			proof := tools.ArtifactEvidence{
				SchemaVersion: tools.CapabilityEvidenceVersion, Kind: a.Kind, LocalImage: localTestImage(image), Image: image,
				BuildKey: a.BuildKey, Platform: a.Platform, BaseImage: a.BaseImage, BuildInputDigest: a.BuildInputDigest,
				BuildContract: a.Environment.BuildContract, EnvironmentFingerprint: a.Environment.EnvironmentFingerprint, Workspace: verification,
			}
			evidence, err := json.Marshal(proof)
			return image, string(evidence), err
		}
		return b.toolWorkerCrashBuilder.Build(ctx, a)
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}
