//go:build integration

package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/storage"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestStatisticsStorageAccountingRollback(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	old := func(revision int64, engine string, at time.Time) storage.Snapshot {
		return storage.Snapshot{Revision: revision, ObservedAt: at, Engine: storage.Engine{ID: engine},
			Sources: []storage.SourceState{{ID: storage.SourceEngineDisk, State: storage.Measured, ObservedAt: at}},
			Categories: []storage.Category{
				{ID: storage.CategoryImages, State: storage.Measured, Bytes: new(int64)},
				{ID: storage.CategorySandboxes, State: storage.Measured, Bytes: new(int64)},
				{ID: storage.CategoryBuildCache, State: storage.Measured, Bytes: new(int64)},
				{ID: storage.CategoryLogs, State: storage.Partial, Bytes: new(int64)},
			},
		}
	}
	clock := time.Now().UTC().Truncate(time.Second)
	legacy := old(1, "engine-a", clock)
	collection := store.database.Collection(StorageCollection)
	if _, err := collection.InsertOne(ctx, bson.M{"_id": storageDocumentID, "requested": 2, "completed": 1, "snapshot": legacy}); err != nil {
		t.Fatal(err)
	}
	service := storage.Service{Repository: store, EngineID: "engine-a"}
	queued, err := service.StatisticsView(ctx)
	if err != nil || !queued.Refresh.Pending || queued.Breakdown == nil || queued.Breakdown.Revision != 1 || !queued.BreakdownStale {
		t.Fatalf("pending refresh did not mark the retained breakdown as stale: %+v, %v", queued, err)
	}
	partial := old(2, "engine-a", clock.Add(time.Minute))
	partial.Sources[0].State = storage.NotMeasured
	if err := store.RecordStorageSnapshot(ctx, partial); err != nil {
		t.Fatal(err)
	}
	view, err := service.View(ctx)
	if err != nil || view.Snapshot.Revision != 2 || view.Breakdown == nil || view.Breakdown.Revision != 1 ||
		!view.Breakdown.ObservedAt.Equal(clock) || !view.BreakdownStale {
		t.Fatalf("partial rollout lost usable breakdown: %+v, %v", view, err)
	}
	// Old workers update snapshot independently and leave the sibling field.
	foreign := old(3, "engine-b", clock.Add(2*time.Minute))
	if _, err := collection.UpdateOne(ctx, bson.M{"_id": storageDocumentID}, bson.M{"$set": bson.M{"snapshot": foreign}}); err != nil {
		t.Fatal(err)
	}
	view, err = service.View(ctx)
	if err != nil || view.Breakdown == nil || view.Breakdown.EngineID != "engine-a" || !view.BreakdownStale {
		t.Fatalf("wrong engine entered fallback: %+v, %v", view, err)
	}
	newer := old(4, "engine-a", clock.Add(3*time.Minute))
	if _, err := collection.UpdateOne(ctx, bson.M{"_id": storageDocumentID}, bson.M{"$set": bson.M{"snapshot": newer}}); err != nil {
		t.Fatal(err)
	}
	view, err = service.View(ctx)
	if err != nil || view.Breakdown == nil || view.Breakdown.Revision != 4 || view.BreakdownStale {
		t.Fatalf("newer compatible old-worker snapshot was ignored: %+v, %v", view, err)
	}
	measured := old(5, "engine-a", clock.Add(4*time.Minute))
	measured.DiskUsage = &storage.DiskUsage{Parts: []storage.DiskUsagePart{{ID: "images", Bytes: 150}}, PreparedImages: &storage.PreparedImageUsage{Count: 2}}
	if err := store.RecordStorageSnapshot(ctx, measured); err != nil {
		t.Fatal(err)
	}
	failed := old(6, "engine-a", clock.Add(5*time.Minute))
	failed.Sources[0].State = storage.NotMeasured
	if err := store.RecordStorageSnapshot(ctx, failed); err != nil {
		t.Fatal(err)
	}
	stats, err := service.StatisticsView(ctx)
	if err != nil || stats.Breakdown == nil || !stats.Breakdown.ObservedAt.Equal(measured.ObservedAt) || stats.Breakdown.Usage == nil ||
		len(stats.Breakdown.Usage.Parts) != 1 || stats.Breakdown.Usage.Parts[0].Bytes != 150 || stats.Breakdown.Usage.PreparedImages == nil ||
		stats.Breakdown.Usage.PreparedImages.Count != 2 || !stats.BreakdownStale {
		t.Fatalf("partial measurement lost disk composition: %+v, %v", stats, err)
	}
	service.EngineID = "engine-c"
	view, err = service.View(ctx)
	if err != nil || view.Breakdown != nil {
		t.Fatalf("foreign fallback leaked: %+v, %v", view, err)
	}
}
