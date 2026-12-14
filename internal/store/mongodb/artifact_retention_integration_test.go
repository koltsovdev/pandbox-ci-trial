//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func retentionStore(t *testing.T) *Store {
	t.Helper()
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

const retentionEngine = "engine-a"

func retentionLocal(seed string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: retentionEngine, ImageID: "sha256:" + strings.Repeat(seed, 64), Platform: "linux/amd64"}
}

// insertReadyArtifact stores a ready tool artifact as materialization leaves
// it, aged past the retention delay.
func insertReadyArtifact(t *testing.T, store *Store, key, seed string, generation int64) tools.Artifact {
	t.Helper()
	ctx := t.Context()
	old := time.Now().UTC().Add(-2 * tools.ArtifactRetentionDelay).Truncate(time.Millisecond)
	local := retentionLocal(seed)
	attemptID := strings.Repeat(seed, 63) + "0"
	candidate := local
	doc := tools.Artifact{
		BuildKey: key, Tool: "codex", Version: "1.0." + seed, SourceIdentity: "npm:" + seed, SourceURL: "https://example.invalid/" + seed, Integrity: "sha512-" + seed,
		Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Status: tools.ArtifactReady, Stage: "verified",
		Generation: generation, Image: local.ImageID, LocalImage: local, CycleStartedAt: old, CycleDeadline: old.Add(time.Hour), CreatedAt: old, UpdatedAt: old,
		Attempt: &tools.MaterializationAttempt{ID: attemptID, Locator: "pandbox-artifact:" + attemptID, EngineID: retentionEngine, Generation: generation, Claimant: "worker", Dispatched: true, Finished: true, Candidate: &candidate},
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, doc); err != nil {
		t.Fatal(err)
	}
	return readArtifact(t, store, key)
}

func readArtifact(t *testing.T, store *Store, key string) tools.Artifact {
	t.Helper()
	a, err := store.Artifact(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func refOf(a tools.Artifact) artifact.Ref {
	return artifact.Ref{BuildKey: a.BuildKey, Generation: a.Generation, LocalImage: a.LocalImage}
}

// TestArtifactRetentionConfirmationAndEvictionExcludeEachOther drives the
// interleavings of the protocol on real MongoDB: a root confirmed after the
// candidate read defeats the eviction; an eviction that wins refuses the
// confirmation; a root removed and added again needs a new confirmation; and
// confirmation names one exact generation and image.
func TestArtifactRetentionConfirmationAndEvictionExcludeEachOther(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	key := strings.Repeat("1", 64)
	insertReadyArtifact(t, store, key, "1", 3)

	// Candidate read, then a consumer stores its root and confirms, then the
	// eviction based on the earlier read is attempted.
	candidates, err := store.ArtifactRetentionCandidates(ctx, "", 10)
	if err != nil || len(candidates) != 1 || candidates[0].TakeSeq != 0 {
		t.Fatalf("candidates = %+v %v", candidates, err)
	}
	read := candidates[0]
	if outcome, err := store.ConfirmArtifact(ctx, refOf(read)); err != nil || outcome != tools.ArtifactConfirmed {
		t.Fatalf("confirm = %v %v", outcome, err)
	}
	if evicted, err := store.EvictArtifact(ctx, read, "unreferenced", 0); err != nil || evicted {
		t.Fatalf("an eviction based on a read before the confirmation won: %v %v", evicted, err)
	}

	// The root goes away and the collector reads again; the same root is
	// added again and confirmed before the eviction: it fails again.
	candidates, _ = store.ArtifactRetentionCandidates(ctx, "", 10)
	read = candidates[0]
	if read.TakeSeq != 1 {
		t.Fatalf("take_seq = %d", read.TakeSeq)
	}
	if outcome, _ := store.ConfirmArtifact(ctx, refOf(read)); outcome != tools.ArtifactConfirmed {
		t.Fatalf("re-added root was not confirmed: %v", outcome)
	}
	if evicted, _ := store.EvictArtifact(ctx, read, "unreferenced", 0); evicted {
		t.Fatal("a re-added root did not defeat the eviction")
	}

	// The retention delay counts from the last confirmation.
	candidates, _ = store.ArtifactRetentionCandidates(ctx, "", 10)
	read = candidates[0]
	if evicted, _ := store.EvictArtifact(ctx, read, "unreferenced", tools.ArtifactRetentionDelay); evicted {
		t.Fatal("a recently confirmed artifact was evicted")
	}

	// Exact identity: another generation, another Engine or another image is
	// refused.
	wrong := refOf(read)
	wrong.Generation = 2
	if outcome, _ := store.ConfirmArtifact(ctx, wrong); outcome != tools.ArtifactRefused {
		t.Fatalf("another generation = %v", outcome)
	}
	wrong = refOf(read)
	wrong.LocalImage.EngineID = "engine-b"
	if outcome, _ := store.ConfirmArtifact(ctx, wrong); outcome != tools.ArtifactRefused {
		t.Fatalf("another Engine = %v", outcome)
	}
	legacy := refOf(read)
	legacy.Generation = 0
	if outcome, _ := store.ConfirmArtifact(ctx, legacy); outcome != tools.ArtifactConfirmed {
		t.Fatalf("a binding without a generation must match the exact image: %v", outcome)
	}
	// A named build key without a record, for the image of another managed
	// artifact, is no permission and touches nothing.
	before := readArtifact(t, store, key).TakeSeq
	if outcome, err := store.ConfirmArtifact(ctx, artifact.Ref{BuildKey: strings.Repeat("9", 64), LocalImage: read.LocalImage}); err != nil || outcome != tools.ArtifactRefused {
		t.Fatalf("missing key with a managed image = %v %v", outcome, err)
	}
	if after := readArtifact(t, store, key).TakeSeq; after != before {
		t.Fatalf("a refused confirmation changed take_seq %d -> %d", before, after)
	}
	// An image no record names is unmanaged, with or without a build key:
	// a Ready release published without an artifact record.
	for _, ref := range []artifact.Ref{{BuildKey: strings.Repeat("9", 64), LocalImage: retentionLocal("9")}, {LocalImage: retentionLocal("9")}} {
		if outcome, err := store.ConfirmArtifact(ctx, ref); err != nil || outcome != tools.ArtifactUnmanaged {
			t.Fatalf("unmanaged image %+v = %v %v", ref, outcome, err)
		}
	}

	// The eviction wins: a later confirmation of the same generation is
	// refused, before the consumer uses anything.
	candidates, _ = store.ArtifactRetentionCandidates(ctx, "", 10)
	read = candidates[0]
	if evicted, err := store.EvictArtifact(ctx, read, "unreferenced", 0); err != nil || !evicted {
		t.Fatalf("evict = %v %v", evicted, err)
	}
	if outcome, _ := store.ConfirmArtifact(ctx, refOf(read)); outcome != tools.ArtifactRefused {
		t.Fatalf("confirmation after eviction = %v", outcome)
	}
	if outcome, _ := store.ConfirmArtifact(ctx, artifact.Ref{LocalImage: read.LocalImage}); outcome != tools.ArtifactRefused {
		t.Fatalf("keyless confirmation after eviction = %v", outcome)
	}
	evicting := readArtifact(t, store, key)
	if evicting.Status != tools.ArtifactFailed || !evicting.CleanupPending || !evicting.EvictionRemoving() {
		t.Fatalf("committed eviction = %+v", evicting)
	}
}

// TestArtifactRetentionRootsReadEveryRoot stores one root of each durable
// kind and checks that the collector reads all of them, and only them.
func TestArtifactRetentionRootsReadEveryRoot(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	put := func(collection string, doc bson.M) {
		t.Helper()
		if _, err := store.database.Collection(collection).InsertOne(ctx, doc); err != nil {
			t.Fatal(collection, err)
		}
	}
	resolution := func(key, seed string) bson.M {
		return bson.M{"workspace_build_key": key, "local_image": retentionLocal(seed)}
	}
	definition := bson.M{"tools": bson.A{}, "services": bson.A{}}
	put(EnvironmentProfilesCollection, bson.M{"_id": "p1", "owner_id": "o", "active": true, "name": "a", "revision": int64(1), "definition": definition, "status": "ready", "ready": resolution("ready-key", "2"), "desired": resolution("desired-key", "3"), "created_at": now, "updated_at": now})
	put(EnvironmentProfilesCollection, bson.M{"_id": "p2", "owner_id": "o", "active": false, "name": "b", "revision": int64(1), "definition": definition, "status": "archived", "ready": resolution("archived-key", "4"), "created_at": now, "updated_at": now})
	// The roots query reads only these session fields; the lifecycle
	// validator is not the subject here.
	if err := store.database.RunCommand(ctx, bson.D{{Key: "collMod", Value: SessionsCollection}, {Key: "validationLevel", Value: "off"}}).Err(); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, status, key, seed string }{
		{"s-pending", "provisioning", "pending-key", "9"}, {"s-failed", "failed", "failed-key", "5"}, {"s-deleted", "deleted", "deleted-key", "6"},
	} {
		put(SessionsCollection, bson.M{"_id": row.id, "idempotency_key": row.id, "status": row.status, "sandbox_image": retentionLocal(row.seed).ImageID, "environment": resolution(row.key, row.seed)})
	}
	binding := credentials.ImageBinding{Artifact: artifact.Ref{BuildKey: "binding-key", Generation: 2, LocalImage: retentionLocal("7")}, Holder: "connection-generation"}
	if _, err := store.InsertCredential(ctx, credentials.Record{ID: "codex:connection", OwnerID: "o", Kind: "codex", Name: "connection", Ciphertext: []byte("sealed"), CreatedAt: now, UpdatedAt: now, ImageBinding: &binding}); err != nil {
		t.Fatal(err)
	}
	base := retentionLocal("a")
	unitBinding := credentials.ImageBinding{Base: &base, Holder: "volume-connection-generation"}
	if _, err := store.InsertCredential(ctx, credentials.Record{ID: "codex:volume-connection", OwnerID: "o", Kind: "codex", Name: "volume-connection", Ciphertext: []byte("sealed"), CreatedAt: now, UpdatedAt: now, ImageBinding: &unitBinding}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestToolsReconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$set": bson.M{"target_build_keys": bson.A{strings.Repeat("8", 64)}}}); err != nil {
		t.Fatal(err)
	}

	roots, err := store.ArtifactRetentionRoots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for key, reason := range map[string]string{"ready-key": "profile_ready", "desired-key": "profile_desired", "failed-key": "session", "binding-key": "integration_binding", strings.Repeat("8", 64): "reconcile_target"} {
		if roots.Keys[key] != reason {
			t.Errorf("root %s = %q, want %q", key, roots.Keys[key], reason)
		}
	}
	for _, key := range []string{"archived-key", "deleted-key"} {
		if roots.Keys[key] != "" {
			t.Errorf("%s must not be a root", key)
		}
	}
	if roots.Images[retentionLocal("7").ImageID] != "integration_binding" || roots.Images[retentionLocal("5").ImageID] != "session" {
		t.Errorf("image roots = %v", roots.Images)
	}
	if roots.Images[base.ImageID] != "integration_binding" || roots.Images[retentionLocal("9").ImageID] != "session" {
		t.Errorf("lost a login or pre-Create session's exact base: %v", roots.Images)
	}

	// Without a consumer announcement of the live manager lease, nothing may
	// be evicted; an expired lease voids the announcement.
	if roots.ConsumersCurrent {
		t.Fatal("consumers are current without an announcement")
	}
	epoch := time.Unix(0, 0).UTC()
	put(ManagerLocksCollection, bson.M{"_id": "manager", "holder_id": strings.Repeat("0", 32), "generation": int64(0), "revision": int64(0), "acquired_at": epoch, "confirmed_at": epoch, "expires_at": epoch})
	grant, acquired, err := store.AcquireManagerLock(ctx, strings.Repeat("a", 32), time.Minute)
	if err != nil || !acquired {
		t.Fatal(acquired, err)
	}
	if err := store.RecordRetentionConsumers(ctx, int64(grant.Generation)); err != nil {
		t.Fatal(err)
	}
	if roots, _ = store.ArtifactRetentionRoots(ctx); !roots.ConsumersCurrent {
		t.Fatal("a live announced lease was not accepted")
	}
	if err := store.ReleaseManagerLock(ctx, strings.Repeat("a", 32)); err != nil {
		t.Fatal(err)
	}
	if roots, _ = store.ArtifactRetentionRoots(ctx); roots.ConsumersCurrent {
		t.Fatal("a released lease with the same generation was accepted")
	}
}

// TestArtifactEvictionCleanupRequeueAndLateWorkers follows one eviction
// through the existing cleanup, the on-demand preparation and a new
// generation, and checks that late results of the old generation change
// nothing.
func TestArtifactEvictionCleanupRequeueAndLateWorkers(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	key := strings.Repeat("2", 64)
	read := insertReadyArtifact(t, store, key, "2", 4)
	if evicted, err := store.EvictArtifact(ctx, read, "unreferenced", tools.ArtifactRetentionDelay); err != nil || !evicted {
		t.Fatalf("evict = %v %v", evicted, err)
	}
	candidate, found, err := store.ArtifactCleanupCandidate(ctx)
	if err != nil || !found || candidate.BuildKey != key {
		t.Fatalf("cleanup does not own the eviction: %+v %v %v", candidate, found, err)
	}
	// A second worker reads the same candidate: the read is not a claim.
	late := candidate
	if done, err := store.CompleteArtifactCleanup(ctx, key, candidate.Generation); err != nil || !done {
		t.Fatalf("complete = %v %v", done, err)
	}
	released := readArtifact(t, store, key)
	if !released.Evicted() || released.LocalImage.ImageID != "" || released.Image != "" || released.Eviction.LocalImage != read.LocalImage {
		t.Fatalf("Mongo still names the removed image: %+v", released)
	}

	if outcome, _ := store.ConfirmArtifact(ctx, refOf(read)); outcome != tools.ArtifactRefused {
		t.Fatalf("a stale consumer of the released generation = %v", outcome)
	}
	// The image is now named only as the released eviction.local_image: a
	// ref with another, missing build key is still refused.
	if outcome, err := store.ConfirmArtifact(ctx, artifact.Ref{BuildKey: strings.Repeat("e", 64), LocalImage: read.LocalImage}); err != nil || outcome != tools.ArtifactRefused {
		t.Fatalf("missing key with a released image = %v %v", outcome, err)
	}

	// A root asks for it: EnsureArtifact prepares it again at once.
	requeued, created, err := store.EnsureArtifact(ctx, tools.Artifact{BuildKey: key}, 4)
	if err != nil || !created || requeued.Status != tools.ArtifactQueued || requeued.Eviction != nil || requeued.Attempt != nil {
		t.Fatalf("requeue = %+v %v %v", requeued, created, err)
	}
	claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker-2", time.Minute)
	if err != nil || !ok || claimed.Generation != read.Generation+1 {
		t.Fatalf("claim = %+v %v %v", claimed, ok, err)
	}
	// Late results of the old generation do not apply to the new one.
	if done, _ := store.CompleteArtifactCleanup(ctx, key, late.Generation); done {
		t.Fatal("a late cleanup completion changed the new generation")
	}
	if deferred, _ := store.DeferArtifactCleanup(ctx, key, late.Generation, 0, time.Second, "late"); deferred {
		t.Fatal("a late cleanup deferral changed the new generation")
	}
	if evicted, _ := store.EvictArtifact(ctx, read, "unreferenced", 0); evicted {
		t.Fatal("an eviction of the old generation applied to the new one")
	}
	current := readArtifact(t, store, key)
	if current.Status != tools.ArtifactBuilding || current.Generation != claimed.Generation || current.CleanupPending {
		t.Fatalf("new generation = %+v", current)
	}
	// A second requeue of an already queued artifact is a conflict.
	if _, err := store.RequeueEvictedArtifact(ctx, key, read.Generation, 4); !errors.Is(err, tools.ErrRetryConflict) {
		t.Fatalf("requeue twice = %v", err)
	}
}

// previousReleaseValidators returns the validators of the previous release:
// the same schemas without the fields this release adds.
func previousReleaseValidators() map[string]bson.M {
	validators := collectionValidators()
	props := func(name string) bson.M { return validators[name]["$jsonSchema"].(bson.M)["properties"].(bson.M) }
	for _, field := range []string{"take_seq", "taken_at", "eviction"} {
		delete(props(ToolArtifactsCollection), field)
	}
	for _, field := range []string{"retention_requested", "retention_completed", "retention_pass", "retention_cursor", "retention_consumers"} {
		delete(props(ToolWorkerStateCollection), field)
	}
	delete(props(CredentialsCollection), "image_binding")
	return validators
}

func installValidators(t *testing.T, store *Store, validators map[string]bson.M) {
	t.Helper()
	for _, name := range []string{ToolArtifactsCollection, ToolWorkerStateCollection, CredentialsCollection} {
		if err := store.database.RunCommand(t.Context(), bson.D{{Key: "collMod", Value: name}, {Key: "validator", Value: validators[name]}, {Key: "validationLevel", Value: "strict"}, {Key: "validationAction", Value: "error"}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestArtifactEvictionRollbackAndReturn is the basic rollback check. The
// previous release installs its validators at Initialize, finds the
// committed eviction as failed cleanup, removes the image and completes
// cleanup its own way, which leaves the eviction marked removing; its Retry
// requeues the artifact without knowing the eviction. Its consumers see a
// failed artifact: admission does not use it, a workspace candidate is
// retried by its schedule at the earliest one hour after updated_at, and a
// warm tool stays failed because EnsureArtifact returns it unchanged. The new
// release then resolves what the previous one left, and a stale eviction never
// enables cleanup of a newer generation.
func TestArtifactEvictionRollbackAndReturn(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	artifacts := store.database.Collection(ToolArtifactsCollection)
	installValidators(t, store, previousReleaseValidators())

	// Previous release: cleanup completes in its own way.
	key := strings.Repeat("3", 64)
	read := insertReadyArtifact(t, store, key, "3", 5)
	if evicted, err := store.EvictArtifact(ctx, read, "unreferenced", 0); err != nil || !evicted {
		t.Fatalf("evict = %v %v", evicted, err)
	}
	previousComplete := mongo.Pipeline{
		bson.D{{Key: "$set", Value: bson.M{"attempt": bson.M{"$mergeObjects": bson.A{"$attempt", bson.M{"finished": true}}}}}},
		bson.D{{Key: "$unset", Value: bson.A{"cleanup_pending", "cleanup_attempts", "cleanup_next_attempt_at", "cleanup_failure", "cleanup_blocked", "cleanup_blocked_at"}}},
	}
	if result, err := artifacts.UpdateOne(ctx, bson.M{"_id": key, "status": tools.ArtifactFailed, "generation": read.Generation, "cleanup_pending": true}, previousComplete); err != nil || result.MatchedCount != 1 {
		t.Fatalf("previous cleanup completion = %v %v", result, err)
	}
	left := readArtifact(t, store, key)
	if left.Status != tools.ArtifactFailed || left.CleanupPending || left.Eviction == nil || left.Eviction.Phase != tools.EvictionRemoving || left.LocalImage != read.LocalImage {
		t.Fatalf("previous release state = %+v", left)
	}
	// What the previous release does with it: not ready for admission, an
	// ordinary scheduled retry, EnsureArtifact unchanged.
	if left.Status == tools.ArtifactReady {
		t.Fatal("previous admission would use the evicted artifact")
	}
	previousAutoRetry := left.UpdatedAt.Add(time.Hour)
	if time.Until(previousAutoRetry) < 50*time.Minute {
		t.Fatalf("previous scheduled retry is due too early: %v", previousAutoRetry)
	}

	// The new release returns: Initialize installs its validators, and the
	// interrupted eviction is resolved from a confirmed absent locator.
	if err := store.ensureValidatedCollections(ctx); err != nil {
		t.Fatal(err)
	}
	thisEngine := artifact.LocalImage{EngineID: retentionEngine, Platform: "linux/amd64"}
	interrupted, found, err := store.InterruptedEviction(ctx, thisEngine)
	if err != nil || !found || interrupted.BuildKey != key {
		t.Fatalf("interrupted = %+v %v %v", interrupted, found, err)
	}
	if resolved, err := store.ResolveInterruptedEviction(ctx, interrupted, true); err != nil || !resolved {
		t.Fatalf("resolve = %v %v", resolved, err)
	}
	if got := readArtifact(t, store, key); !got.Evicted() || got.LocalImage.ImageID != "" {
		t.Fatalf("returned release state = %+v", got)
	}
	// The same state with the image still present reopens cleanup instead.
	presentKey := strings.Repeat("4", 64)
	present := insertReadyArtifact(t, store, presentKey, "4", 2)
	if evicted, _ := store.EvictArtifact(ctx, present, "unreferenced", 0); !evicted {
		t.Fatal("evict present")
	}
	if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": presentKey}, previousComplete); err != nil {
		t.Fatal(err)
	}
	interrupted, _, _ = store.InterruptedEviction(ctx, thisEngine)
	if resolved, _ := store.ResolveInterruptedEviction(ctx, interrupted, false); !resolved {
		t.Fatal("present image did not reopen cleanup")
	}
	reopened := readArtifact(t, store, presentKey)
	if !reopened.CleanupPending || !reopened.EvictionRemoving() {
		t.Fatalf("reopened = %+v", reopened)
	}
	// Reopened, the record belongs to the bounded cleanup: neither pending
	// nor, after its retry limit, blocked cleanup is offered as interrupted
	// again, so one record whose observation keeps failing cannot hold the
	// pass.
	if a, found, _ := store.InterruptedEviction(ctx, thisEngine); found {
		t.Fatalf("a reopened cleanup is offered as interrupted: %+v", a)
	}
	if blocked, err := store.BlockArtifactCleanup(ctx, reopened, "still in use"); err != nil || !blocked {
		t.Fatalf("block reopened = %v %v", blocked, err)
	}
	if a, found, _ := store.InterruptedEviction(ctx, thisEngine); found {
		t.Fatalf("a blocked cleanup is offered as interrupted: %+v", a)
	}

	// An interrupted record of another Engine sorts first. It is never
	// returned to this Engine and does not hide this Engine's later record;
	// the other Engine is given only its own.
	foreignKey, laterKey := strings.Repeat("0", 64), strings.Repeat("8", 64)
	for _, k := range []string{foreignKey, laterKey} {
		a := insertReadyArtifact(t, store, k, k[:1], 3)
		if evicted, err := store.EvictArtifact(ctx, a, "unreferenced", 0); err != nil || !evicted {
			t.Fatalf("evict %s = %v %v", k[:1], evicted, err)
		}
		if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": k}, previousComplete); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": foreignKey}, bson.M{"$set": bson.M{"attempt.engine_id": "engine-b", "local_image.engine_id": "engine-b"}}); err != nil {
		t.Fatal(err)
	}
	if a, found, err := store.InterruptedEviction(ctx, thisEngine); err != nil || !found || a.BuildKey != laterKey {
		t.Fatalf("this Engine's interrupted record was hidden: %+v %v %v", a.BuildKey, found, err)
	}
	if a, found, err := store.InterruptedEviction(ctx, artifact.LocalImage{EngineID: "engine-b", Platform: "linux/amd64"}); err != nil || !found || a.BuildKey != foreignKey {
		t.Fatalf("the other Engine's record = %+v %v %v", a.BuildKey, found, err)
	}
	if a, found, err := store.InterruptedEviction(ctx, artifact.LocalImage{EngineID: retentionEngine, Platform: "linux/arm64"}); err != nil || found {
		t.Fatalf("a record of another platform was returned: %+v %v", a.BuildKey, err)
	}
	for _, k := range []string{foreignKey, laterKey} {
		if _, err := artifacts.DeleteOne(ctx, bson.M{"_id": k}); err != nil {
			t.Fatal(err)
		}
	}

	// Previous release Retry before its claim: the artifact is queued in the
	// same generation with the stale eviction. Nothing may restart cleanup.
	installValidators(t, store, previousReleaseValidators())
	retryKey := strings.Repeat("5", 64)
	retried := insertReadyArtifact(t, store, retryKey, "5", 7)
	if evicted, _ := store.EvictArtifact(ctx, retried, "unreferenced", 0); !evicted {
		t.Fatal("evict retried")
	}
	if _, err := artifacts.UpdateOne(ctx, bson.M{"_id": retryKey}, previousComplete); err != nil {
		t.Fatal(err)
	}
	// The previous Retry: same filter and update, without the eviction.
	if result, err := artifacts.UpdateOne(ctx, bson.M{"_id": retryKey, "status": tools.ArtifactFailed, "generation": retried.Generation, "cleanup_pending": bson.M{"$ne": true}}, bson.M{
		"$set":   bson.M{"status": tools.ArtifactQueued, "stage": "waiting_for_builder", "admission_slot": 1, "updated_at": time.Now().UTC()},
		"$unset": bson.M{"attempt": "", "image": "", "local_image": "", "evidence": "", "cleanup_attempts": ""},
	}); err != nil || result.MatchedCount != 1 {
		t.Fatalf("previous retry = %v %v", result, err)
	}
	if err := store.ensureValidatedCollections(ctx); err != nil {
		t.Fatal(err)
	}
	if a, found, _ := store.InterruptedEviction(ctx, thisEngine); found && a.BuildKey == retryKey {
		t.Fatal("a stale eviction of a queued artifact was offered for resolution")
	}
	if c, found, _ := store.ArtifactCleanupCandidate(ctx); found && c.BuildKey == retryKey {
		t.Fatal("a queued artifact was offered to cleanup")
	}
	queued := readArtifact(t, store, retryKey)
	if queued.Evicted() || queued.EvictionRemoving() {
		t.Fatalf("stale eviction applies to the queued artifact: %+v", queued)
	}
	if _, err := store.RequeueEvictedArtifact(ctx, retryKey, retried.Generation, 4); !errors.Is(err, tools.ErrRetryConflict) {
		t.Fatalf("requeue of a queued artifact = %v", err)
	}
}

// TestCredentialImageBindingChangesWithItsVersion checks that the open
// binding is set and removed by the same compare-and-set as the ciphertext,
// so a late writer of an older version cannot replace or drop it, and that
// the previous release's version write leaves a binding the new manager
// derives again.
func TestCredentialImageBindingChangesWithItsVersion(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	first := credentials.ImageBinding{Artifact: artifact.Ref{BuildKey: "k1", Generation: 1, LocalImage: retentionLocal("1")}, Holder: "g1"}
	record := credentials.Record{ID: "codex:connection", OwnerID: "o", Kind: "codex", Name: "connection", Ciphertext: []byte("v1"), CreatedAt: now, UpdatedAt: now, ImageBinding: &first}
	if ok, err := store.InsertCredential(ctx, record); err != nil || !ok {
		t.Fatal(ok, err)
	}
	second := credentials.ImageBinding{Artifact: artifact.Ref{BuildKey: "k2", Generation: 1, LocalImage: retentionLocal("2")}, Holder: "g2"}
	next := record
	next.Ciphertext, next.ImageBinding = []byte("v2"), &second
	if ok, err := store.ReplaceCredentialVersion(ctx, next, []byte("v1")); err != nil || !ok {
		t.Fatal(ok, err)
	}
	// A late transition from v1 that would remove the binding loses.
	stale := record
	stale.Ciphertext, stale.ImageBinding = []byte("v1-late"), nil
	if ok, _ := store.ReplaceCredentialVersion(ctx, stale, []byte("v1")); ok {
		t.Fatal("a late writer of an older version replaced the binding")
	}
	stored, err := store.CredentialByID(ctx, "codex:connection")
	if err != nil || stored.ImageBinding == nil || *stored.ImageBinding != second || string(stored.Ciphertext) != "v2" {
		t.Fatalf("stored = %+v %v", stored, err)
	}
	// The previous release reads the record without the field and writes a
	// new version without touching it; the binding is then stale until the
	// new manager derives it again, which the retention announcement waits for.
	if result, err := store.database.Collection(CredentialsCollection).UpdateOne(ctx, bson.M{"_id": "codex:connection", "ciphertext": []byte("v2")}, bson.M{"$set": bson.M{"ciphertext": []byte("v3")}}); err != nil || result.ModifiedCount != 1 {
		t.Fatal(result, err)
	}
	stored, _ = store.CredentialByID(ctx, "codex:connection")
	derived := stored
	derived.Ciphertext, derived.ImageBinding = []byte("v4"), nil
	if ok, err := store.ReplaceCredentialVersion(ctx, derived, []byte("v3")); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if stored, _ = store.CredentialByID(ctx, "codex:connection"); stored.ImageBinding != nil {
		t.Fatalf("the derived write did not replace the stale binding: %+v", stored.ImageBinding)
	}
	t.Run("definite version write rejection", func(t *testing.T) {
		rejected := []byte("rejected-version")
		if err := store.database.RunCommand(t.Context(), bson.D{
			{Key: "collMod", Value: CredentialsCollection},
			{Key: "validator", Value: bson.M{"ciphertext": bson.M{"$ne": rejected}}},
		}).Err(); err != nil {
			t.Fatal(err)
		}
		derived.Ciphertext = rejected
		applied, err := store.ReplaceCredentialVersion(t.Context(), derived, []byte("v4"))
		var serverError mongo.WriteException
		if applied || !errors.Is(err, credentials.ErrWriteRejected) ||
			!errors.As(err, &serverError) || !serverError.HasErrorCode(121) {
			t.Fatalf("validation rejection = %v, %v", applied, err)
		}
		current, err := store.CredentialByID(t.Context(), "codex:connection")
		if err != nil || string(current.Ciphertext) != "v4" {
			t.Fatalf("rejected write replaced the record: %v", err)
		}
	})
}

// TestRetentionOwnershipIsReadWithoutReacquiring checks the ownership read a
// retention step repeats before each state-changing write: it reports the
// live owner, does not give ownership back to a worker that lost it, and
// fences the pass writes of that worker.
func TestRetentionOwnershipIsReadWithoutReacquiring(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	old, current := strings.Repeat("a", 32), strings.Repeat("b", 32)
	if err := store.TouchWorkerHeartbeat(ctx, old, zeroFingerprint, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if owned, err := store.RetentionOwnershipCurrent(ctx, old); err != nil || !owned {
		t.Fatalf("live owner = %v %v", owned, err)
	}
	if err := store.RequestArtifactRetention(ctx); err != nil {
		t.Fatal(err)
	}
	// The heartbeat of the old worker expires and another worker takes over.
	if _, err := store.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$set": bson.M{"heartbeat_at": time.Now().UTC().Add(-time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	if owned, err := store.RetentionOwnershipCurrent(ctx, old); err != nil || owned {
		t.Fatalf("an expired owner = %v %v", owned, err)
	}
	if err := store.TouchWorkerHeartbeat(ctx, current, zeroFingerprint, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if owned, err := store.RetentionOwnershipCurrent(ctx, old); err != nil || owned {
			t.Fatalf("the old worker regained ownership by reading it: %v %v", owned, err)
		}
	}
	if owned, err := store.RetentionOwnershipCurrent(ctx, current); err != nil || !owned {
		t.Fatalf("new owner = %v %v", owned, err)
	}
	if err := store.AdvanceRetentionPass(ctx, old, 1, "x"); !errors.Is(err, tools.ErrWorkerOwnership) {
		t.Fatalf("old worker advanced the pass: %v", err)
	}
	if err := store.CompleteRetentionPass(ctx, old, 1); !errors.Is(err, tools.ErrWorkerOwnership) {
		t.Fatalf("old worker completed the pass: %v", err)
	}
	if pass, err := store.RetentionPass(ctx); err != nil || pass.Completed != 0 || pass.Cursor != "" {
		t.Fatalf("pass = %+v %v", pass, err)
	}
}

// TestBlockedEvictionCleanupReopensOnRetry follows a release whose cleanup
// exhausted its budget. Demand does not requeue it and does not drop the
// locator; an explicit Retry reopens cleanup of the same attempt once (a
// repeated request changes nothing); the confirmed completion records the
// release; demand then prepares the next generation, and late results of the
// old one change nothing.
func TestBlockedEvictionCleanupReopensOnRetry(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	key := strings.Repeat("6", 64)
	read := insertReadyArtifact(t, store, key, "6", 2)
	if evicted, err := store.EvictArtifact(ctx, read, "unreferenced", tools.ArtifactRetentionDelay); err != nil || !evicted {
		t.Fatalf("evict = %v %v", evicted, err)
	}
	candidate, found, err := store.ArtifactCleanupCandidate(ctx)
	if err != nil || !found {
		t.Fatalf("cleanup candidate = %v %v", found, err)
	}
	if blocked, err := store.BlockArtifactCleanup(ctx, candidate, "image in use"); err != nil || !blocked {
		t.Fatalf("block = %v %v", blocked, err)
	}
	ageArtifact(t, store, key)
	if ensured, created, err := store.EnsureArtifact(ctx, tools.Artifact{BuildKey: key}, 4); err != nil || created || !ensured.EvictionRemoving() || ensured.Attempt == nil || ensured.Attempt.Locator != read.Attempt.Locator {
		t.Fatalf("demand changed a blocked eviction: %+v %v %v", ensured, created, err)
	}
	reopened, err := store.RetryArtifact(ctx, key, read.Generation, "operator-retry-1", 4)
	if err != nil || reopened.Status != tools.ArtifactFailed || !reopened.CleanupPending || reopened.CleanupBlocked || reopened.CleanupAttempts != 0 ||
		reopened.Generation != read.Generation || reopened.Attempt == nil || reopened.Attempt.Locator != read.Attempt.Locator || !reopened.EvictionRemoving() {
		t.Fatalf("retry did not reopen cleanup of the same attempt: %+v %v", reopened, err)
	}
	// The same request again is a no-op; it does not grant another budget.
	if _, found, _ := store.ArtifactCleanupCandidate(ctx); !found {
		t.Fatal("reopened cleanup is not a candidate")
	}
	if deferred, err := store.DeferArtifactCleanup(ctx, key, read.Generation, 0, time.Millisecond, "still in use"); err != nil || !deferred {
		t.Fatalf("defer = %v %v", deferred, err)
	}
	if repeated, err := store.RetryArtifact(ctx, key, read.Generation, "operator-retry-1", 4); err != nil || repeated.CleanupAttempts != 1 {
		t.Fatalf("a repeated retry changed the budget: %+v %v", repeated, err)
	}
	if done, err := store.CompleteArtifactCleanup(ctx, key, read.Generation); err != nil || !done {
		t.Fatalf("complete = %v %v", done, err)
	}
	if released := readArtifact(t, store, key); !released.Evicted() || released.LocalImage.ImageID != "" {
		t.Fatalf("released = %+v", released)
	}
	requeued, created, err := store.EnsureArtifact(ctx, tools.Artifact{BuildKey: key}, 4)
	if err != nil || !created || requeued.Status != tools.ArtifactQueued {
		t.Fatalf("requeue = %+v %v %v", requeued, created, err)
	}
	claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker-2", time.Minute)
	if err != nil || !ok || claimed.Generation != read.Generation+1 {
		t.Fatalf("claim = %+v %v %v", claimed, ok, err)
	}
	if done, _ := store.CompleteArtifactCleanup(ctx, key, read.Generation); done {
		t.Fatal("a late cleanup completion changed the new generation")
	}
	if _, err := store.RetryArtifact(ctx, key, read.Generation, "operator-retry-2", 4); !errors.Is(err, tools.ErrRetryConflict) {
		t.Fatalf("a late retry of the old generation = %v", err)
	}
	if current := readArtifact(t, store, key); current.Status != tools.ArtifactBuilding || current.Generation != claimed.Generation {
		t.Fatalf("new generation = %+v", current)
	}
}

// ageArtifact moves updated_at past the Retry cooldown.
func ageArtifact(t *testing.T, store *Store, key string) {
	t.Helper()
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(t.Context(), bson.M{"_id": key}, bson.M{"$set": bson.M{"updated_at": time.Now().UTC().Add(-2 * tools.ArtifactRetryCooldown)}}); err != nil {
		t.Fatal(err)
	}
}

// TestCandidateReadyWithoutArtifactRecordStaysUsable keeps the compatibility
// path of admission: a Ready release published without an artifact record is
// admitted while it is the current candidate, and confirming its stored ref
// is not refused, because no stored link ties that ref to a managed artifact.
func TestCandidateReadyWithoutArtifactRecordStaysUsable(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	profile, err := store.EnvironmentProfile(ctx, "owner", environment.DefaultProfileID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	local := retentionLocal("a")
	resolution := environment.Resolution{
		ResolvedAt: now, ValidUntil: now.Add(2 * time.Hour), Platform: local.Platform,
		BaseImage: "sha256:" + strings.Repeat("b", 64), BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "prebuilt", BuildInputDigest: "prebuilt",
		Tools:          []environment.Tool{{ID: "codex", Version: "0.157.0", Backend: "npm", SourceIdentity: "npm:@openai/codex@0.157.0", CatalogRev: 1}},
		WorkspaceImage: local.ImageID, LocalImage: local, Services: []environment.Service{},
	}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, profile.Revision, resolution, now); err != nil || !applied {
		t.Fatalf("desired = %v %v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, profile.Revision, resolution.EnvironmentFingerprint, resolution, now); err != nil || !applied {
		t.Fatalf("ready = %v %v", applied, err)
	}
	if _, err := store.Artifact(ctx, resolution.WorkspaceBuildKey); !errors.Is(err, session.ErrToolUnavailable) {
		t.Fatalf("the fixture must have no artifact record: %v", err)
	}
	admitted, err := store.EnvironmentProfileForAdmission(ctx, "owner", profile.ID)
	if err != nil || admitted.Ready == nil || admitted.Ready.WorkspaceBuildKey != resolution.WorkspaceBuildKey {
		t.Fatalf("admission = %+v %v", admitted.Ready, err)
	}
	ref := artifact.Ref{BuildKey: admitted.Ready.WorkspaceBuildKey, Generation: admitted.Ready.ArtifactGeneration, LocalImage: admitted.Ready.LocalImage}
	if outcome, err := store.ConfirmArtifact(ctx, ref); err != nil || outcome != tools.ArtifactUnmanaged {
		t.Fatalf("confirmation of the admitted ref = %v %v", outcome, err)
	}
	catalog, err := tools.NewCatalogService(store, tools.ServiceConfig{BaseImage: resolution.BaseImage, Platform: local.Platform, RecipeRevision: tools.CurrentRecipeRevision})
	if err != nil {
		t.Fatal(err)
	}
	if allowed, err := catalog.ConfirmArtifactUse(ctx, ref); err != nil || !allowed {
		t.Fatalf("session confirmation = %v %v", allowed, err)
	}
}
