package resources

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// noGraphs fails a read of any graph.
type noGraphs struct {
	*statisticsRepo
	latest ComputeSample
}

func (r noGraphs) LatestStatisticsCompute(context.Context, time.Time, time.Time) (ComputeSample, error) {
	return r.latest, nil
}

func (noGraphs) StatisticsCompute(context.Context, SeriesWindow, bool, string) ([]ComputePoint, error) {
	panic("read the compute graph")
}

func (noGraphs) StatisticsDisk(context.Context, SeriesWindow, DiskStream, string) ([]DiskPoint, error) {
	panic("read a disk graph")
}

func TestReadingsAreTheLatestPartOfStatistics(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	point := appRuntime.ResourceSnapshot{CapturedAt: now.Add(-time.Minute), TotalCPUs: 8, Sessions: []appRuntime.SessionResources{{SessionID: "one", CPUPercent: 100, MemoryBytes: 300, UptimeSecond: 30}}}
	serve := func(repo Repository) *Service {
		service, err := NewService(repo, fixedMonitor{snapshot: point}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		service.now = func() time.Time { return now }
		return service
	}
	repo := &statisticsRepo{capture: point}
	stats, err := serve(repo).Statistics(t.Context(), "owner", "", Range{Duration: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	readings, err := serve(noGraphs{statisticsRepo: repo}).Readings(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	want := Readings{Compute: stats.CurrentCompute, Filesystem: stats.Filesystem.StreamState, Disk: stats.CurrentDisk, SandboxDisk: stats.SandboxDisk.StreamState, Sandboxes: stats.Sandboxes}
	if readings.Compute == nil || readings.Disk == nil || len(readings.Sandboxes) != 2 || readings.SandboxDisk.State != "stale" || !reflect.DeepEqual(readings, want) {
		t.Fatalf("readings = %+v\nwant %+v", readings, want)
	}

	repo.capture = appRuntime.ResourceSnapshot{}
	if empty, err := serve(noGraphs{statisticsRepo: repo}).Readings(t.Context(), "owner"); err != nil || empty.Compute != nil || empty.Filesystem.State != "unavailable" {
		t.Fatalf("nothing measured = %+v, %v", empty, err)
	}
	low := ComputePoint{At: now, CPUPercent: new(float64), MemoryBytes: new(uint64), CPUCoverage: &MetricCoverage{Known: 1, Expected: 2}}
	if partly, err := serve(noGraphs{statisticsRepo: repo, latest: ComputeSample{Point: low}}).Readings(t.Context(), "owner"); err != nil || partly.Compute == nil || !partly.Compute.Unusable {
		t.Fatalf("half measured = %+v, %v", partly.Compute, err)
	}
}

func TestSandboxComputeUsable(t *testing.T) {
	known := func(n int) *MetricCoverage { return &MetricCoverage{Known: n, Expected: 100} }
	for name, c := range map[string]struct {
		compute SandboxCompute
		want    bool
	}{
		"whole":     {SandboxCompute{VCPU: new(float64), MemoryBytes: new(uint64), CPUCoverage: known(95), MemoryCoverage: known(100)}, true},
		"uncounted": {SandboxCompute{VCPU: new(float64), MemoryBytes: new(uint64)}, true},
		"no CPU":    {SandboxCompute{MemoryBytes: new(uint64)}, false},
		"no memory": {SandboxCompute{VCPU: new(float64)}, false},
		"low CPU":   {SandboxCompute{VCPU: new(float64), MemoryBytes: new(uint64), CPUCoverage: known(94)}, false},
		"low RAM":   {SandboxCompute{VCPU: new(float64), MemoryBytes: new(uint64), MemoryCoverage: known(94)}, false},
	} {
		if got := c.compute.Usable(); got != c.want {
			t.Errorf("%s: usable = %t", name, got)
		}
	}
}
