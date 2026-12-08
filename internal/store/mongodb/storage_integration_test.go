//go:build integration

package mongodb

import (
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestManualEvictionRequestNamesOneGeneration requests the release of a
// ready generation. A wrong generation or image is refused as stale; a
// repeated request is the same request; a consumer confirmation after the
// candidate read makes the compare-and-set fail; a later request evicts with
// the reason "manual" and no churn delay; a request left for an older
// generation never applies to the newer one.
func TestManualEvictionRequestNamesOneGeneration(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	a := insertReadyArtifact(t, store, "a-manual", "1", 3)
	for _, wrong := range []struct {
		generation int64
		image      string
	}{{2, a.LocalImage.ImageID}, {3, retentionLocal("9").ImageID}} {
		if err := store.RequestManualEviction(ctx, a.BuildKey, wrong.generation, wrong.image); !errors.Is(err, tools.ErrManualEvictionStale) {
			t.Fatalf("stale selection accepted: %v", err)
		}
	}
	for range 2 {
		if err := store.RequestManualEviction(ctx, a.BuildKey, 3, a.LocalImage.ImageID); err != nil {
			t.Fatal(err)
		}
	}
	pass, err := store.RetentionPass(ctx)
	// Each stored request asks for a pass after it is stored, a repeated one
	// too; a refused selection asks for none.
	if err != nil || pass.Requested != 2 {
		t.Fatalf("each accepted request asks for a retention pass: %+v %v", pass, err)
	}
	candidate, found, err := store.ManualEvictionCandidate(ctx)
	if err != nil || !found || candidate.BuildKey != a.BuildKey || candidate.ManualEviction.State != tools.ManualEvictionRequested {
		t.Fatalf("candidate %+v %v %v", candidate.ManualEviction, found, err)
	}
	// A consumer confirms the generation after the candidate read.
	if outcome, err := store.ConfirmArtifact(ctx, refOf(a)); err != nil || outcome != tools.ArtifactConfirmed {
		t.Fatalf("confirm %v %v", outcome, err)
	}
	if evicted, err := store.EvictArtifact(ctx, candidate, "manual", 0); err != nil || evicted {
		t.Fatalf("an eviction after a confirmation: %v %v", evicted, err)
	}
	if decided, err := store.DecideManualEviction(ctx, candidate, tools.ManualEvictionChanged, "changed"); err != nil || !decided {
		t.Fatalf("decide %v %v", decided, err)
	}
	if _, found, err := store.ManualEvictionCandidate(ctx); err != nil || found {
		t.Fatalf("a decided request is still pending: %v", err)
	}
	// Asked again, the confirmed-a-moment-ago generation is released: the
	// churn delay does not apply to a manual request.
	if err := store.RequestManualEviction(ctx, a.BuildKey, 3, a.LocalImage.ImageID); err != nil {
		t.Fatal(err)
	}
	candidate, found, err = store.ManualEvictionCandidate(ctx)
	if err != nil || !found {
		t.Fatalf("a repeated request is not pending: %v %v", found, err)
	}
	if evicted, err := store.EvictArtifact(ctx, candidate, "manual", 0); err != nil || !evicted {
		t.Fatalf("manual eviction %v %v", evicted, err)
	}
	records, err := store.StorageImages(ctx, "", 10)
	if err != nil || len(records) != 1 || records[0].State != storage.ImageRemoving || records[0].Removal.Reason != "manual" || records[0].ImageID != a.LocalImage.ImageID {
		t.Fatalf("records %+v %v", records, err)
	}

	// A request recorded for generation 1 of an artifact that is now ready
	// as generation 2 is obsolete.
	b := insertReadyArtifact(t, store, "b-newer", "2", 2)
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": b.BuildKey}, bson.M{"$set": bson.M{"manual_eviction": tools.ManualEviction{Generation: 1, State: tools.ManualEvictionRequested, RequestedAt: time.Now()}}}); err != nil {
		t.Fatal(err)
	}
	if c, found, err := store.ManualEvictionCandidate(ctx); err != nil || found {
		t.Fatalf("an older generation's request applied to a newer one: %s %v", c.BuildKey, err)
	}
}

// TestRetentionHoldsLeaveTheChurnClockAlone records why a pass kept a
// generation; updated_at, which the churn delay reads, does not move.
func TestRetentionHoldsLeaveTheChurnClockAlone(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	a := insertReadyArtifact(t, store, "a-held", "1", 1)
	a.RetentionHold = &tools.RetentionHold{Reason: "session", Generation: 1, ObservedAt: time.Now().UTC().Truncate(time.Millisecond)}
	if err := store.RecordRetentionHolds(ctx, []tools.Artifact{a}); err != nil {
		t.Fatal(err)
	}
	after := readArtifact(t, store, a.BuildKey)
	if !after.UpdatedAt.Equal(a.UpdatedAt) || after.RetentionHold == nil || after.RetentionHold.Reason != "session" {
		t.Fatalf("updated_at %v -> %v, hold %+v", a.UpdatedAt, after.UpdatedAt, after.RetentionHold)
	}
	records, err := store.StorageImages(ctx, "", 10)
	if err != nil || len(records) != 1 || records[0].Hold == nil || records[0].Hold.Reason != "session" {
		t.Fatalf("records %+v %v", records, err)
	}
}

// TestStorageStateKeepsTheLastSnapshot merges requests, keeps the last
// successful snapshot through a failure and an older write, and leaves a
// settings refresh pending when an in-flight measurement completes.
func TestStorageStateKeepsTheLastSnapshot(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	collection := store.database.Collection(StorageCollection)
	for range 3 {
		if err := store.RequestStorageMeasurement(ctx); err != nil {
			t.Fatal(err)
		}
	}
	requests, err := store.StorageRequests(ctx)
	if err != nil || requests.Requested != 3 || requests.Completed != 0 || requests.Snapshot != nil {
		t.Fatalf("requests %+v %v", requests, err)
	}
	snapshot := storage.Snapshot{Revision: 3, ObservedAt: time.Now().UTC().Truncate(time.Millisecond), Engine: storage.Engine{ID: "engine-a"}, Categories: []storage.Category{{ID: storage.CategoryImages, State: storage.NotMeasured, Reason: "time_budget"}}}
	if err := store.RecordStorageSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	// An older release left its last change count in the BSON document.
	if _, err := collection.UpdateOne(ctx, bson.M{"_id": storageDocumentID},
		bson.M{"$set": bson.M{"changed": int64(3), "snapshot.changes": int64(2)}}); err != nil {
		t.Fatal(err)
	}
	service := storage.Service{Repository: store, EngineID: "engine-a"}
	if view, err := service.View(ctx); err != nil || view.Freshness.State != storage.FreshnessCurrent {
		t.Fatalf("legacy counter should be ignored: %+v %v", view, err)
	}
	if err := store.RequestStorageMeasurement(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordStorageFailure(ctx, 4, "engine_unavailable"); err != nil {
		t.Fatal(err)
	}
	older := snapshot
	older.Revision = 2
	if err := store.RecordStorageSnapshot(ctx, older); err != nil {
		t.Fatal(err)
	}
	state, found, err := store.StorageState(ctx)
	if err != nil || !found || state.Snapshot == nil || state.Snapshot.Revision != 3 || state.Failure == nil || state.Failure.Revision != 4 || state.Completed != 4 {
		t.Fatalf("state %+v %v", state, err)
	}
	if c := state.Snapshot.Categories[0]; c.Bytes != nil || c.State != storage.NotMeasured {
		t.Fatalf("an unknown value was stored as a number: %+v", c)
	}
	view, err := storage.Service{Repository: store, EngineID: "engine-a"}.View(ctx)
	if err != nil || view.Freshness.State != storage.FreshnessStale || view.Refresh.Failure == nil {
		t.Fatalf("view %+v %v", view, err)
	}

	if err := store.RequestStorageMeasurement(ctx); err != nil {
		t.Fatal(err)
	}
	// Capture the revision as the worker does before collection starts.
	requests, err = store.StorageRequests(ctx)
	if err != nil || requests.Requested != 5 || requests.Completed != 4 {
		t.Fatalf("in-flight requests %+v %v", requests, err)
	}
	settings, err := store.UpdateStorageSettings(ctx, 0, storage.Settings{CompanionProjects: []string{"legacy"}})
	if err != nil || settings.Revision != 1 {
		t.Fatalf("settings %+v %v", settings, err)
	}
	snapshot.Revision = requests.Requested
	if err := store.RecordStorageSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if view, err := service.View(ctx); err != nil || view.Freshness.State != storage.FreshnessStale || !view.Refresh.Pending || view.Snapshot == nil || view.Snapshot.Revision != 5 {
		t.Fatalf("a snapshot from before the settings change is current: %+v %v", view, err)
	}
	if _, err := store.UpdateStorageSettings(ctx, 0, storage.Settings{}); !errors.Is(err, storage.ErrSettingsConflict) {
		t.Fatalf("a stale settings revision was accepted: %v", err)
	}
	if companions, err := store.CompanionProjects(ctx); err != nil || len(companions) != 1 || companions[0] != "legacy" {
		t.Fatalf("companions %v %v", companions, err)
	}
	snapshot.Revision = 6
	if err := store.RecordStorageSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if view, err := service.View(ctx); err != nil || view.Freshness.State != storage.FreshnessCurrent || view.Refresh.Pending || view.Snapshot == nil || view.Snapshot.Revision != 6 {
		t.Fatalf("a snapshot after the settings change is not current: %+v %v", view, err)
	}
	// An old reader still decodes the new snapshot. Its comparison with
	// the retained counter conservatively marks the snapshot stale.
	var legacy struct {
		Changed  int64 `bson:"changed"`
		Snapshot struct {
			Changes  int64 `bson:"changes"`
			Revision int64 `bson:"revision"`
		} `bson:"snapshot"`
	}
	if err := collection.FindOne(ctx, bson.M{"_id": storageDocumentID}).Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Changed != 3 || legacy.Snapshot.Revision != 6 || legacy.Snapshot.Changes != 0 {
		t.Fatalf("unexpected BSON on rollback: %+v", legacy)
	}
	if stats, err := store.DatabaseStatistics(ctx); err != nil || stats.FSTotalBytes <= 0 || stats.FSUsedBytes <= 0 {
		t.Fatalf("database statistics %+v %v", stats, err)
	}
	prepared, err := store.PreparedImageIDs(ctx)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("prepared %v %v", prepared, err)
	}
}
