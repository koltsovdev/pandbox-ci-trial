//go:build integration

package mongodb

import (
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestResourcePoolRecordCASKeepsSandboxLimits(t *testing.T) {
	store, _ := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := store.LoadResourcePool(ctx); err != nil || got != (appRuntime.ResourcePoolRecord{}) {
		t.Fatalf("default record = %+v: %v", got, err)
	}
	limits := appRuntime.WorkspaceLimitSettings{Revision: 1, CPUPercent: 50, MemoryGB: 4}
	if matched, err := store.SaveWorkspaceLimitsCAS(ctx, 0, limits); err != nil || !matched {
		t.Fatalf("save limits = %v: %v", matched, err)
	}
	first := appRuntime.ResourcePoolRecord{Revision: 1, ContainerID: strings.Repeat("a", 64)}
	for _, bad := range []struct {
		expected int64
		record   appRuntime.ResourcePoolRecord
	}{
		{0, appRuntime.ResourcePoolRecord{Revision: 1, ContainerID: "pool"}},
		{0, appRuntime.ResourcePoolRecord{Revision: 2, ContainerID: first.ContainerID}},
		{-1, appRuntime.ResourcePoolRecord{Revision: 0, ContainerID: first.ContainerID}},
	} {
		if matched, err := store.SaveResourcePoolCAS(ctx, bad.expected, bad.record); err == nil || matched {
			t.Fatalf("invalid record %+v saved: %v", bad, err)
		}
	}
	if matched, err := store.SaveResourcePoolCAS(ctx, 0, first); err != nil || !matched {
		t.Fatalf("first save = %v: %v", matched, err)
	}
	if matched, err := store.SaveResourcePoolCAS(ctx, 0, first); err != nil || matched {
		t.Fatalf("second create = %v: %v", matched, err)
	}
	second := appRuntime.ResourcePoolRecord{Revision: 2, ContainerID: strings.Repeat("b", 64)}
	if matched, err := store.SaveResourcePoolCAS(ctx, 2, appRuntime.ResourcePoolRecord{Revision: 3, ContainerID: second.ContainerID}); err != nil || matched {
		t.Fatalf("stale revision = %v: %v", matched, err)
	}
	if matched, err := store.SaveResourcePoolCAS(ctx, 1, second); err != nil || !matched {
		t.Fatalf("replace = %v: %v", matched, err)
	}
	if got, err := store.LoadResourcePool(ctx); err != nil || got != second {
		t.Fatalf("record = %+v: %v", got, err)
	}
	slice := appRuntime.ResourcePoolRecord{Revision: 3, SystemdSlice: appRuntime.PoolSliceName(strings.Repeat("f", 32))}
	if matched, err := store.SaveResourcePoolCAS(ctx, 2, slice); err != nil || !matched {
		t.Fatalf("save slice = %v: %v", matched, err)
	}
	if got, err := store.LoadResourcePool(ctx); err != nil || got != slice {
		t.Fatalf("slice = %+v: %v", got, err)
	}
	if got, err := store.LoadWorkspaceLimits(ctx); err != nil || got != limits {
		t.Fatalf("limits after pool writes = %+v: %v", got, err)
	}
}
