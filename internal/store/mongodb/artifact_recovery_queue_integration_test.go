//go:build integration

package mongodb

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMaterializationRecoveryKeepsBudgetAndReleasesDrainedAttempt(t *testing.T) {
	t.Run("stopped Solve releases its slot while cleanup waits", testStoppedManagedBuildReleasesCapacity)
	t.Run("live prior leases follow the new heartbeat", testLiveManagedRecoveryClaims)
	s, ctx, _ := catalogIntegrationStore(t)
	item := toolWorkerCrashArtifact("interrupted-managed-solve")
	if _, _, err := s.EnsureArtifact(ctx, item, 2); err != nil {
		t.Fatal(err)
	}
	claim := func() tools.Artifact {
		t.Helper()
		a, claimed, err := s.claimLegacyImageFixture(ctx, "worker", time.Minute)
		if err != nil || !claimed || a.BuildKey != item.BuildKey {
			t.Fatalf("claim=%t %v", claimed, err)
		}
		return a
	}
	a := claim()
	executions := tools.ArtifactMaxAttempts - 1
	retries := tools.ArtifactMaxAttempts - 1
	collection := s.database.Collection(ToolArtifactsCollection)
	if _, err := collection.UpdateByID(ctx, a.BuildKey, bson.M{"$set": bson.M{
		"execution_attempts": executions, "infrastructure_retries": retries,
	}}); err != nil {
		t.Fatal(err)
	}
	attempt := &tools.MaterializationAttempt{ID: strings.Repeat("a", 64), Locator: "pandbox-artifact:" + strings.Repeat("a", 64),
		EngineID: "engine", BuilderContainerID: strings.Repeat("b", 64), Generation: a.Generation, Claimant: a.Claimant, Dispatched: true}
	if ok, err := s.SaveArtifactMaterialization(ctx, a, attempt); err != nil || !ok {
		t.Fatalf("dispatch receipt=%t %v", ok, err)
	}
	a.Attempt = attempt
	for range 3 {
		old := a
		if ok, err := s.DeferArtifactMaterialization(ctx, a, false, time.Now().UTC()); err != nil || !ok {
			t.Fatalf("observation could not defer=%t %v", ok, err)
		}
		waiting, err := s.Artifact(ctx, a.BuildKey)
		if err != nil || waiting.Attempt == nil || waiting.Attempt.ID != attempt.ID ||
			waiting.ExecutionAttempts != executions || waiting.InfrastructureRetries != retries || !waiting.CycleDeadline.Equal(a.CycleDeadline) ||
			waiting.NextAttemptAt == nil || waiting.Status != tools.ArtifactQueued {
			t.Fatalf("observation changed the attempt, counters or cycle: %+v %v", waiting, err)
		}
		if _, ok, err := s.claimLegacyImageFixture(ctx, "early", time.Minute); err != nil || ok {
			t.Fatalf("backoff was bypassed=%t %v", ok, err)
		}
		if _, err := collection.UpdateByID(ctx, a.BuildKey, bson.M{"$set": bson.M{"next_attempt_at": time.Unix(0, 0)}}); err != nil {
			t.Fatal(err)
		}
		a = claim()
		if ok, err := s.DeferArtifactMaterialization(ctx, old, true, time.Now().UTC()); err != nil || ok {
			t.Fatalf("stale recovery cleared the attempt=%t %v", ok, err)
		}
	}
	if ok, err := s.DeferArtifactMaterialization(ctx, a, true, time.Now().UTC()); err != nil || !ok {
		t.Fatalf("drained action could not release its attempt=%t %v", ok, err)
	}
	a = claim()
	if a.Attempt != nil || a.ExecutionAttempts != executions || a.InfrastructureRetries != retries {
		t.Fatalf("drain did not return ordinary fresh work: %+v", a)
	}
	if started, ok, err := s.StartArtifactExecution(ctx, a, time.Now().UTC()); err != nil || !ok || started.ExecutionAttempts != executions+1 {
		t.Fatalf("fresh execution did not charge exactly one attempt=%t %v", ok, err)
	}
}

const priorManagedWorker = "old-managed-worker"

// The replacement uses the production heartbeat and both production claim APIs.
// The Mongo-only test pauses before Docker. The physical test runs BuildOne
// unchanged through Stop, retirement and release.
type managedRestartStore struct {
	*Store
	pauseBeforeBuild bool
	beforeClaim      func(context.Context)
	reservation      tools.PreparationSlot
	claimed          tools.Artifact
}

func (r *managedRestartStore) AcquirePreparationSlot(ctx context.Context, worker string, lease time.Duration) (tools.PreparationSlot, bool, error) {
	if err := r.TouchWorkerHeartbeat(ctx, worker, strings.Repeat("d", 64), time.Now().UTC()); err != nil {
		return tools.PreparationSlot{}, false, err
	}
	slot, acquired, err := r.Store.AcquirePreparationSlot(ctx, worker, lease)
	if acquired && err == nil {
		r.reservation = slot
	}
	return slot, acquired, err
}

func (r *managedRestartStore) ClaimArtifact(ctx context.Context, worker string, lease time.Duration) (tools.Artifact, bool, error) {
	if r.beforeClaim != nil {
		r.beforeClaim(ctx)
	}
	a, ok, err := r.Store.ClaimArtifact(ctx, worker, lease)
	if ok && err == nil {
		r.claimed = a
		if r.pauseBeforeBuild {
			return tools.Artifact{}, false, nil
		}
	}
	return a, ok, err
}

func (r *managedRestartStore) ReleasePreparationSlot(ctx context.Context, slot tools.PreparationSlot) error {
	if r.pauseBeforeBuild {
		return nil
	}
	return r.Store.ReleasePreparationSlot(ctx, slot)
}

func seedLiveManagedRestart(t *testing.T, ctx context.Context, s *Store, platform, engineID, builderID string) (tools.PreparationSlot, tools.Artifact, tools.Artifact) {
	t.Helper()
	old := toolWorkerCrashArtifact("live-interrupted-managed-solve")
	old.Platform = platform
	if _, _, err := s.EnsureArtifact(ctx, old, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchWorkerHeartbeat(ctx, priorManagedWorker, strings.Repeat("a", 64), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	const lease = 21 * time.Minute
	slot, ok, err := s.AcquirePreparationSlot(ctx, priorManagedWorker, lease)
	if err != nil || !ok {
		t.Fatalf("old reservation: %t %v", ok, err)
	}
	a, ok, err := s.claimLegacyImageFixture(ctx, priorManagedWorker, lease)
	if err != nil || !ok || a.BuildKey != old.BuildKey {
		t.Fatalf("old artifact claim: %+v %t %v", a, ok, err)
	}
	slot.BuildKey, slot.Generation, slot.Kind, slot.Stage = a.BuildKey, a.Generation, "build", "materializing"
	if err := s.UpdatePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(builderID+"\x00"+a.BuildKey)))
	a.Attempt = &tools.MaterializationAttempt{ID: id, Locator: "pandbox-artifact:" + id, EngineID: engineID,
		BuilderContainerID: builderID, Generation: a.Generation, Claimant: a.Claimant, Dispatched: true}
	claim := a
	claim.Attempt = nil
	if ok, err := s.SaveArtifactMaterialization(ctx, claim, a.Attempt); err != nil || !ok {
		t.Fatalf("save old dispatch: %t %v", ok, err)
	}
	return slot, a, queueManagedRestartFollower(t, ctx, s, platform)
}

func queueManagedRestartFollower(t *testing.T, ctx context.Context, s *Store, platform string) tools.Artifact {
	t.Helper()
	workspace := environment.Resolution{Platform: platform, BaseImage: "scratch", BuildContract: "fixture", BuildInputDigest: strings.Repeat("c", 64)}
	var err error
	workspace.WorkspaceBuildKey, workspace.EnvironmentFingerprint, err = workspace.Identity()
	if err != nil {
		t.Fatal(err)
	}
	next := tools.Artifact{Kind: tools.ArtifactWorkspaceEnvironment, Environment: &workspace, BuildKey: workspace.WorkspaceBuildKey,
		Platform: workspace.Platform, BaseImage: workspace.BaseImage, BuildInputDigest: workspace.BuildInputDigest,
		BuildInput: []byte("frozen"), Status: tools.ArtifactQueued}
	if _, err := s.profileCollection().InsertOne(ctx, environment.Profile{ID: "next-user-build", OwnerID: "owner", Name: "Next user build", Active: true, Revision: 1,
		Status: "preparing", Desired: &workspace, PreparationRequestedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnsureArtifact(ctx, next, 2); err != nil {
		t.Fatal(err)
	}
	return next
}

func expireManagedWorkerHeartbeat(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	if err := s.TouchWorkerHeartbeat(ctx, priorManagedWorker, strings.Repeat("a", 64), time.Now().UTC().Add(-31*time.Second)); err != nil {
		t.Fatal(err)
	}
}

func testLiveManagedRecoveryClaims(t *testing.T) {
	t.Run("reservation does not bypass a changed claim", testChangedManagedRecoveryClaim)
	s, ctx, _ := catalogIntegrationStore(t)
	slot, old, next := seedLiveManagedRestart(t, ctx, s, "linux/amd64", "fixture-engine", strings.Repeat("e", 64))
	if _, ok, err := s.AcquirePreparationSlot(ctx, "unowned-worker", time.Minute); err != nil || ok {
		t.Fatalf("non-owner displaced live work: %t %v", ok, err)
	}
	// Only the heartbeat expires. The old slot and artifact still have minutes left.
	expireManagedWorkerHeartbeat(t, ctx, s)
	if !time.Now().Before(slot.LeaseUntil) || !time.Now().Before(*old.LeaseExpiresAt) {
		t.Fatal("the regression did not preserve both prior live leases")
	}
	store := &managedRestartStore{Store: s, pauseBeforeBuild: true}
	w := newToolWorkerForCrashTest(t, store, toolWorkerCrashBuilder{})
	if err := w.BuildOne(ctx); err != nil {
		t.Fatal(err)
	}
	a := store.claimed
	if a.BuildKey != old.BuildKey || a.Generation != old.Generation+1 || a.Attempt == nil || a.Attempt.ID != old.Attempt.ID ||
		!a.CycleDeadline.Equal(old.CycleDeadline) || !store.reservation.Recovery || store.reservation.RecoveryClaimant != priorManagedWorker {
		t.Fatalf("live takeover did not fence the saved attempt: %+v %+v", store.reservation, a)
	}
	if applied, err := s.SaveArtifactMaterialization(ctx, old, old.Attempt); err != nil || applied {
		t.Fatalf("the prior claimant could still change the attempt: %t %v", applied, err)
	}
	if pending, err := s.Artifact(ctx, next.BuildKey); err != nil || pending.Status != tools.ArtifactQueued {
		t.Fatalf("the recovery claim changed a different build: %+v %v", pending, err)
	}
}

func testChangedManagedRecoveryClaim(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	_, old, _ := seedLiveManagedRestart(t, ctx, s, "linux/amd64", "fixture-engine", strings.Repeat("e", 64))
	expireManagedWorkerHeartbeat(t, ctx, s)
	store := &managedRestartStore{Store: s, pauseBeforeBuild: true, beforeClaim: func(ctx context.Context) {
		if _, err := s.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, old.BuildKey,
			bson.M{"$set": bson.M{"lease_expires_at": old.LeaseExpiresAt.Add(time.Minute)}}); err != nil {
			t.Fatal(err)
		}
	}}
	w := newToolWorkerForCrashTest(t, store, toolWorkerCrashBuilder{})
	if err := w.BuildOne(ctx); err != nil {
		t.Fatal(err)
	}
	if store.reservation.RecoveryClaimant != priorManagedWorker || store.claimed.BuildKey != "" {
		t.Fatalf("the reservation let a superseded observation take the claim: %+v %+v", store.reservation, store.claimed)
	}
	stored, err := s.Artifact(ctx, old.BuildKey)
	if err != nil || stored.Claimant != old.Claimant || stored.Generation != old.Generation || stored.Attempt == nil || stored.Attempt.ID != old.Attempt.ID {
		t.Fatalf("a changed claim was overwritten: %+v %v", stored, err)
	}
}

func testStoppedManagedBuildReleasesCapacity(t *testing.T) {
	for _, alreadyFailed := range []bool{false, true} {
		name := "running claim"
		if alreadyFailed {
			name = "already failed with cleanup due later"
		}
		t.Run(name, func(t *testing.T) {
			s, ctx, _ := catalogIntegrationStore(t)
			incumbent, old, _ := seedLiveManagedRestart(t, ctx, s, "linux/amd64", "fixture-engine", strings.Repeat("e", 64))
			expireManagedWorkerHeartbeat(t, ctx, s)
			replacement := &managedRestartStore{Store: s, pauseBeforeBuild: true}
			if err := newToolWorkerForCrashTest(t, replacement, toolWorkerCrashBuilder{}).BuildOne(ctx); err != nil {
				t.Fatal(err)
			}
			a, slot := replacement.claimed, replacement.reservation
			if a.Attempt == nil || a.Attempt.ID != old.Attempt.ID || !slot.Recovery {
				t.Fatalf("exact legacy recovery was not claimed: %+v %+v", a, slot)
			}
			slot.Generation = a.Generation
			if err := s.UpdatePreparationSlot(ctx, slot); err != nil {
				t.Fatal(err)
			}
			fingerprint := strings.Repeat("d", 64)
			if err := s.TouchWorkerHeartbeat(ctx, slot.WorkerID, fingerprint, time.Now().UTC().Add(-workerHeartbeatLease-time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := s.ConfirmManagedRecoveryAuthority(ctx, slot, a); !errors.Is(err, tools.ErrWorkerOwnership) {
				t.Fatalf("unowned worker can stop the builder: %v", err)
			}
			if err := s.TouchWorkerHeartbeat(ctx, slot.WorkerID, fingerprint, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if err := s.ConfirmManagedRecoveryAuthority(ctx, slot, a); err != nil {
				t.Fatalf("the matching Worker and slot lack authority: %v", err)
			}
			if alreadyFailed {
				if ok, err := s.RecordArtifactFailure(ctx, a.BuildKey, a.Claimant, a.Generation, tools.Failure{
					Class: tools.FailureConfiguration, Code: "artifact_retry_exhausted", Stage: "materializing", Message: "Build budget exhausted.",
				}); err != nil || !ok {
					t.Fatalf("record old terminal state: %t %v", ok, err)
				}
				if ok, err := s.DeferArtifactCleanup(ctx, a.BuildKey, a.Generation, 0, 2*tools.ArtifactCycleBudget, tools.ManagedCleanupDrainUnconfirmed); err != nil || !ok {
					t.Fatalf("seed existing later cleanup deadline: %t %v", ok, err)
				}
				var err error
				a, err = s.Artifact(ctx, a.BuildKey)
				if err != nil {
					t.Fatal(err)
				}
			}

			now := time.Now().UTC().Truncate(time.Millisecond)
			stale := a
			wrong := *a.Attempt
			wrong.BuilderContainerID = strings.Repeat("f", 64)
			stale.Attempt = &wrong
			if ok, err := s.RetireStoppedManagedBuild(ctx, stale, now); err != nil || ok {
				t.Fatalf("stale attempt changed state: %t %v", ok, err)
			}
			if ok, err := s.RetireStoppedManagedBuild(ctx, a, now); err != nil || !ok {
				t.Fatalf("record stopped Solve: %t %v", ok, err)
			}
			stored, err := s.Artifact(ctx, a.BuildKey)
			if err != nil || stored.Status != tools.ArtifactFailed || !stored.CleanupPending || stored.CleanupFailure != tools.ManagedSolveStopped ||
				stored.Claimant != "" || stored.LeaseExpiresAt != nil || stored.Generation != a.Generation ||
				stored.Attempt == nil || !stored.Attempt.Finished || stored.Attempt.ID != old.Attempt.ID {
				t.Fatalf("stopped Solve was not kept as predecessor-readable cleanup: %+v %v", stored, err)
			}
			wantDue := now.Add(tools.ArtifactCycleBudget)
			if alreadyFailed {
				wantDue = *a.CleanupNextAttemptAt
				if stored.LastFailure == nil || stored.LastFailure.Code != a.LastFailure.Code ||
					stored.Failure != a.Failure || !stored.UpdatedAt.Equal(a.UpdatedAt) || stored.CleanupAttempts != a.CleanupAttempts {
					t.Fatalf("stopping the Solve overwrote the prior failure or cleanup budget: %+v before %+v", stored, a)
				}
			}
			if stored.CleanupNextAttemptAt == nil || !stored.CleanupNextAttemptAt.Equal(wantDue) {
				t.Fatalf("quiet deadline=%v want %v", stored.CleanupNextAttemptAt, wantDue)
			}

			// Crash after the row CAS, before dropping the live reservation.
			if !time.Now().Before(incumbent.LeaseUntil) || !time.Now().Before(*old.LeaseExpiresAt) || !time.Now().Before(slot.LeaseUntil) {
				t.Fatal("the regression ran after an incumbent lease expired")
			}
			fresh, ok, err := s.AcquirePreparationSlot(ctx, "next-worker", time.Minute)
			if err != nil || !ok || fresh.Recovery {
				t.Fatalf("pending alias cleanup still occupies the slot: %+v %t %v", fresh, ok, err)
			}
			if _, found, err := s.ArtifactCleanupCandidate(ctx); err != nil || found {
				t.Fatalf("alias cleanup reached the queue before its deadline: %t %v", found, err)
			}
			if _, err := s.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, a.BuildKey,
				bson.M{"$set": bson.M{"cleanup_next_attempt_at": now.Add(-time.Second)}}); err != nil {
				t.Fatal(err)
			}
			cleanup, found, err := s.ArtifactCleanupCandidate(ctx)
			if err != nil || !found || cleanup.BuildKey != a.BuildKey || cleanup.Generation != a.Generation ||
				cleanup.Attempt == nil || cleanup.Attempt.ID != old.Attempt.ID {
				t.Fatalf("cleanup selected the wrong generation: %+v %t %v", cleanup, found, err)
			}
			if ok, err := s.CompleteArtifactCleanup(ctx, cleanup.BuildKey, cleanup.Generation-1); err != nil || ok {
				t.Fatalf("stale generation could close the attempt: %t %v", ok, err)
			}
			if ok, err := s.CompleteArtifactCleanup(ctx, cleanup.BuildKey, cleanup.Generation); err != nil || !ok {
				t.Fatalf("close the exact cleanup receipt: %t %v", ok, err)
			}
			got, err := s.Artifact(ctx, a.BuildKey)
			if err != nil || got.CleanupPending || got.Status != tools.ArtifactFailed || got.Attempt == nil ||
				!got.Attempt.Finished || got.Attempt.ID != old.Attempt.ID {
				t.Fatalf("clearing cleanup lost the predecessor attempt: %+v %v", got, err)
			}
		})
	}
}

func TestRetireUnusedPrewarmsProtectsClaimsRetriesAndRoots(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	seed := func(name string, priority int) tools.Artifact {
		t.Helper()
		a := toolWorkerCrashArtifact(name)
		a.Priority = priority
		stored, inserted, err := s.EnsureArtifact(ctx, a, 8)
		if err != nil || !inserted {
			t.Fatalf("seed %s: %t %v", name, inserted, err)
		}
		return stored
	}
	claimed := seed("claimed-before-retirement", 50)
	latest := seed("current-warm", 50)
	root := seed("live-reconcile", 10)
	retried := seed("retry-before-retirement", 10)
	obsolete := seed("obsolete-warm", 10)
	fence := untouchedWarmQueueFilter(bson.A{latest.Tool})
	if a, ok, err := s.claimLegacyImageFixture(ctx, "worker", time.Minute); err != nil || !ok || a.BuildKey != claimed.BuildKey {
		t.Fatalf("claim did not win on selected row=%t %v", ok, err)
	}
	// Simulate a Retry write after scanning, even if status and generation
	// are still as observed by the retirement scan.
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, retried.BuildKey, bson.M{"$set": bson.M{
		"retry_receipt": tools.RetryReceipt{OperationID: "owner-retry", CreatedAt: time.Now().UTC()},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{claimed.BuildKey, retried.BuildKey} {
		if removed, err := s.retireUntouchedWarmArtifact(ctx, fence, key); err != nil || removed {
			t.Fatalf("stale prewarm selection removed protected work: %t %v", removed, err)
		}
	}
	if err := s.ensurePreparationPool(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.database.Collection(ToolWorkerStateCollection).UpdateByID(ctx, tools.WorkerStateID,
		bson.M{"$set": bson.M{"target_build_keys": bson.A{root.BuildKey}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireUnusedPrewarms(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{claimed.BuildKey, retried.BuildKey, root.BuildKey} {
		if _, err := s.Artifact(ctx, key); err != nil {
			t.Fatalf("protected row disappeared: %s %v", key, err)
		}
	}
	for _, key := range []string{obsolete.BuildKey, latest.BuildKey} {
		if _, err := s.Artifact(ctx, key); !errors.Is(err, session.ErrToolUnavailable) {
			t.Fatalf("unused speculative row retained: %v", err)
		}
	}
}
