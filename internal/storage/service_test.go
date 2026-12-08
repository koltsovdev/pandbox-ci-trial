package storage

import (
	"context"
	"testing"
	"time"
)

type fakeRepository struct {
	state     State
	records   []ImageRecord
	requests  int
	removals  []string
	removeErr error
}

func (r *fakeRepository) StorageState(context.Context) (State, bool, error) {
	return r.state, true, nil
}
func (r *fakeRepository) StatisticsStorageState(ctx context.Context) (State, bool, error) {
	return r.StorageState(ctx)
}
func (*fakeRepository) StatisticsStorageVersion(context.Context) (StatisticsVersion, error) {
	return StatisticsVersion{}, nil
}
func (r *fakeRepository) RequestStorageMeasurement(context.Context) error {
	r.requests++
	r.state.Requested++
	return nil
}
func (r *fakeRepository) UpdateStorageSettings(_ context.Context, expected int64, s Settings) (Settings, error) {
	s.Revision = expected + 1
	return s, nil
}
func (r *fakeRepository) StorageImages(_ context.Context, after string, limit int) ([]ImageRecord, error) {
	var page []ImageRecord
	for _, record := range r.records {
		if record.BuildKey > after && len(page) < limit {
			page = append(page, record)
		}
	}
	return page, nil
}
func (r *fakeRepository) RequestManualEviction(_ context.Context, key string, _ int64, _ string) error {
	r.removals = append(r.removals, key)
	return r.removeErr
}

// TestViewFreshness reads the stored state without measuring: no snapshot,
// a current one, one with a pending refresh, one after a failed attempt
// and one from another Engine.
func TestViewFreshness(t *testing.T) {
	now := time.Now()
	repository := &fakeRepository{}
	service := Service{Repository: repository, EngineID: "engine-a", Now: func() time.Time { return now }}
	view, err := service.View(t.Context())
	if err != nil || view.Freshness.State != FreshnessNone || view.Snapshot != nil || view.Settings.CompanionProjects == nil {
		t.Fatalf("empty view %+v %v", view, err)
	}
	repository.state = State{Requested: 2, Completed: 2, Snapshot: &Snapshot{Revision: 2, ObservedAt: now.Add(-time.Minute), Engine: Engine{ID: "engine-a"}}}
	if view, _ = service.View(t.Context()); view.Freshness.State != FreshnessCurrent || *view.Freshness.AgeSeconds != 60 || view.Refresh.Pending {
		t.Fatalf("current %+v", view)
	}
	if view, _ = service.Refresh(t.Context()); view.Freshness.State != FreshnessStale || !view.Refresh.Pending || repository.requests != 1 || view.Snapshot.Revision != 2 || len(view.Freshness.Reasons) != 0 {
		t.Fatalf("after a refresh %+v", view)
	}
	repository.state.Completed = 3
	repository.state.Snapshot = &Snapshot{Revision: 3, ObservedAt: now, Engine: Engine{ID: "engine-a"}}
	if view, _ = service.View(t.Context()); view.Freshness.State != FreshnessCurrent || view.Refresh.Pending {
		t.Fatalf("after the new snapshot %+v", view)
	}
	repository.state.Requested, repository.state.Completed = 4, 4
	repository.state.Failure = &Failure{Revision: 4, Reason: "engine_unavailable"}
	if view, _ = service.View(t.Context()); view.Freshness.State != FreshnessStale || view.Refresh.Failure == nil || view.Snapshot == nil || view.Snapshot.Revision != 3 || len(view.Freshness.Reasons) != 1 || view.Freshness.Reasons[0] != "last_measurement_failed" {
		t.Fatalf("after a failure the last snapshot stays, marked stale: %+v", view)
	}
	repository.state = State{Requested: 1, Completed: 1, Snapshot: &Snapshot{Revision: 1, ObservedAt: now, Engine: Engine{ID: "engine-b"}}}
	if view, _ = service.View(t.Context()); view.Freshness.State != FreshnessStale || len(view.Freshness.Reasons) != 1 || view.Freshness.Reasons[0] != "other_engine" || view.Snapshot == nil || view.Snapshot.Engine.ID != "engine-b" {
		t.Fatalf("another Engine %+v", view)
	}
}

// TestImagesCarryTheLastMeasuredSizes pages V1's images and adds the sizes of
// the last snapshot; a removed image carries none.
func TestImagesCarryTheLastMeasuredSizes(t *testing.T) {
	unique := int64(40)
	repository := &fakeRepository{state: State{Snapshot: &Snapshot{ObservedAt: time.Now(), ImageSizes: []ImageSize{{ImageID: "sha256:a", SizeBytes: 100, UniqueBytes: &unique}, {ImageID: "sha256:b", SizeBytes: 50}}}}}
	for i := range imagePageLimit + 1 {
		key := string(rune('A'+i/26)) + string(rune('a'+i%26))
		repository.records = append(repository.records, ImageRecord{BuildKey: key, ImageID: "sha256:c", State: ImageReady})
	}
	repository.records[0].ImageID = "sha256:a"
	repository.records[1].ImageID, repository.records[1].State = "sha256:b", ImageRemoved
	service := Service{Repository: repository}
	page, err := service.Images(t.Context(), "")
	if err != nil || len(page.Images) != imagePageLimit || page.NextCursor != repository.records[imagePageLimit-1].BuildKey || page.MeasuredAt == nil {
		t.Fatalf("page %d %q %v", len(page.Images), page.NextCursor, err)
	}
	if first := page.Images[0]; first.SizeBytes == nil || *first.UniqueBytes != 40 {
		t.Fatalf("first %+v", first)
	}
	if removed := page.Images[1]; removed.SizeBytes != nil {
		t.Fatalf("a removed image carries a size: %+v", removed)
	}
	if next, _ := service.Images(t.Context(), page.NextCursor); len(next.Images) != 1 || next.NextCursor != "" {
		t.Fatalf("next %+v", next)
	}
	if err := service.RequestRemoval(t.Context(), "k", 1, "not-an-image"); err != ErrRemovalInvalid || len(repository.removals) != 0 {
		t.Fatalf("an invalid selection reached the store: %v", err)
	}
	if _, err := service.UpdateSettings(t.Context(), 0, []string{"Not A Project"}); err != ErrSettingsInvalid {
		t.Fatalf("invalid companion accepted: %v", err)
	}
}
