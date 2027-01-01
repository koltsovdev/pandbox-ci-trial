package mobileview

import (
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/storage"
)

func TestStorageTellsOnlyKnownNames(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	size := int64(5)
	categories := []storage.Category{
		{ID: storage.CategoryStateFiles, State: storage.Partial, Bytes: &size, Reason: "included_in:mount:/SECRET", Items: []storage.Item{
			{ID: "mount:/SECRET", State: storage.Measured, Bytes: &size},
			{ID: "tool_cache", State: storage.NotMeasured, Kind: storage.KindFiles, Source: storage.SourceDirectories, Reason: "included_in:worker_state", Detail: true, ObservedAt: at},
			{ID: "worker_state", State: storage.NotMeasured, Kind: storage.KindFiles, Source: "SECRET", Reason: "included_in:mount:/SECRET", ObservedAt: at},
			{ID: "volumes:SECRET", State: storage.Measured, Bytes: &size},
		}},
		{ID: "SECRET", State: storage.Measured},
		{ID: storage.CategoryToolUnits, State: storage.NotMeasured, Reason: storage.ReasonTimeBudget},
	}
	before := encoded(t, categories)
	source := storage.View{
		Snapshot: &storage.Snapshot{Revision: 3, StartedAt: at, ObservedAt: at, DurationMS: 9, Engine: storage.Engine{OperatingSystem: "SECRET"},
			Filesystems: []storage.Filesystem{{ID: "mount:/SECRET", Note: "SECRET"}}, Sources: []storage.SourceState{{ID: "SECRET", Reason: "unreadable:mount:/SECRET"}},
			Categories: categories, Images: storage.ImageTotals{State: storage.NotMeasured, Reason: "SECRET"}},
		Breakdown: &storage.DiskAccounting{EngineID: "SECRET", Revision: 3, ObservedAt: at, Categories: categories,
			Usage: &storage.DiskUsage{Parts: []storage.DiskUsagePart{{ID: "SECRET", Bytes: 1}, {ID: "tool_units", Bytes: 2}}, PreparedImages: &storage.PreparedImageUsage{Count: 1}}},
		BreakdownStale: true,
		Freshness:      storage.Freshness{State: storage.FreshnessStale, Reasons: []string{"other_engine"}},
		Refresh:        storage.Refresh{Pending: true, State: "queued", Reason: "SECRET", RequestedRevision: 4, CompletedRevision: 3, Failure: &storage.Failure{Revision: 4, Reason: "SECRET", At: at}},
		Settings:       storage.Settings{Revision: 1, CompanionProjects: []string{"SECRET"}},
	}
	const when = `"2027-01-01T10:00:00Z"`
	const known = `[{"id":"state_files","state":"partial","bytes":5,"reason":"unknown","items":[` +
		`{"id":"tool_cache","state":"not_measured","kind":"directory_walk","detail":true,"source":"directory_walk","reason":"included_in:worker_state","observed_at":` + when + `},` +
		`{"id":"worker_state","state":"not_measured","kind":"directory_walk","source":"unknown","reason":"unknown","observed_at":` + when + `}]},` +
		`{"id":"tool_units","state":"not_measured","reason":"time_budget"}]`
	wantJSON(t, "storage", FromStorage(source), `{"snapshot":{"revision":3,"started_at":`+when+`,"observed_at":`+when+`,"duration_ms":9,"categories":`+known+`,"images":{"state":"not_measured","reason":"unknown"}},`+
		`"breakdown":{"revision":3,"observed_at":`+when+`,"categories":`+known+`,"usage":{"parts":[{"id":"tool_units","bytes":2}],"prepared_images":{"count":1}}},"breakdown_stale":true,`+
		`"freshness":{"state":"stale","reasons":["other_engine"]},`+
		`"refresh":{"pending":true,"last_failure":{"revision":4,"reason":"unknown","at":`+when+`},"state":"queued","reason":"unknown","requested_revision":4,"completed_revision":3}}`)
	wantJSON(t, "the browser's answer changed", categories, before)
	if source.Refresh.Failure.Reason != "SECRET" {
		t.Fatal("the stored failure changed")
	}

	empty := encoded(t, FromStorage(storage.View{Freshness: storage.Freshness{State: storage.FreshnessNone}}))
	if !strings.HasPrefix(empty, `{"snapshot":null,"freshness":{"state":"none"},"refresh":{"pending":false`) {
		t.Fatal(empty)
	}
}

// Standard directory names can appear both as items and in the reason
// another directory has no size of its own.
func TestStorageIncludesStandardMounts(t *testing.T) {
	for _, id := range storage.StandardMounts {
		if !storageItemIDs[id] || storageReason(storage.IncludedInPrefix+id) == storageUnknown {
			t.Errorf("missing standard storage item %q", id)
		}
	}
}
