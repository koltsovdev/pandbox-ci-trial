package resources

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type statisticsRepo struct {
	memoryRepository
	coarseError   error
	written       int
	capture       appRuntime.ResourceSnapshot
	coarse        bool
	window        SeriesWindow
	overlay       string
	computeWrites []ComputeSample
	coarseWrites  []ComputeSample
}

func TestStatisticsReportsUsabilityByScope(t *testing.T) {
	at := time.Now().UTC()
	legacy := ComputePoint{At: at.Add(-time.Minute), CPUPercent: new(float64), MemoryBytes: new(uint64)}
	mostlyCovered := &MetricCoverage{Known: 72, Expected: 74}
	usable := ComputePoint{At: at, CPUPercent: new(float64), MemoryBytes: new(uint64),
		CPUCoverage: mostlyCovered, MemoryCoverage: mostlyCovered,
		SandboxVCPU: new(float64), SandboxMemory: new(uint64),
		SandboxCPUCoverage: &MetricCoverage{Known: 0, Expected: 1},
		SandboxRAMCoverage: &MetricCoverage{Known: 1, Expected: 1},
	}
	low := usable
	low.At = at.Add(time.Minute)
	low.CPUCoverage = &MetricCoverage{Known: 1, Expected: 71}
	low.MemoryCoverage = &MetricCoverage{Known: 8, Expected: 71}
	low.SandboxCPUCoverage = low.SandboxRAMCoverage
	readings := statisticsReadings{current: ComputeSample{Point: low}, to: low.At,
		compute: HistorySeries[ComputePoint]{Points: []ComputePoint{legacy, usable, low}}}
	stats := readings.assemble(nil)
	points := stats.Compute.Points
	if points[0].Unusable || points[1].Unusable || !points[1].SandboxUnusable ||
		!points[2].Unusable || points[2].SandboxUnusable || !stats.CurrentCompute.Unusable {
		t.Fatalf("unexpected point usability: %+v", points)
	}
	if stats.Compute.State != "stale" || stats.Compute.LastGoodAt == nil || !stats.Compute.LastGoodAt.Equal(at) {
		t.Fatalf("the low-coverage point replaced the last usable reading: %+v", stats.Compute.StreamState)
	}
}

func (r *statisticsRepo) InsertStatisticsCompute(_ context.Context, sample ComputeSample, coarse bool) error {
	if coarse {
		r.coarseWrites = append(r.coarseWrites, sample)
	} else {
		r.computeWrites = append(r.computeWrites, sample)
	}
	return nil
}

func (r *statisticsRepo) LatestStatisticsCompute(context.Context, time.Time, time.Time) (ComputeSample, error) {
	return ComputeSample{}, nil
}

func (r *statisticsRepo) InsertCoarseResourceSample(context.Context, appRuntime.ResourceSnapshot) error {
	r.written++
	return r.coarseError
}

func (r *statisticsRepo) StatisticsCompute(_ context.Context, window SeriesWindow, coarse bool, sandbox string) ([]ComputePoint, error) {
	r.coarse, r.window, r.overlay = coarse, window, sandbox
	return nil, nil
}

func (r *statisticsRepo) LatestResourceSample(context.Context, time.Time, time.Time) (appRuntime.ResourceSnapshot, error) {
	return r.capture, nil
}

func (r *statisticsRepo) StatisticsDisk(context.Context, SeriesWindow, DiskStream, string) ([]DiskPoint, error) {
	return nil, nil
}

func (r *statisticsRepo) LatestStatisticsDisk(_ context.Context, stream DiskStream, _, _ time.Time) (DiskObservation, time.Time, error) {
	at := r.capture.CapturedAt
	if stream == FilesystemStream {
		return DiskObservation{At: at, Filesystem: &FilesystemUsage{TotalBytes: 100}}, time.Time{}, nil
	}
	used := int64(20)
	return DiskObservation{At: at.Add(-DiskCadence), Sandboxes: []SandboxDiskUsage{
		{SandboxID: "one", AttributedUsage: AttributedUsage{Bytes: &used}},
	}}, at, nil
}

func (r *statisticsRepo) StatisticsSandboxIDs(context.Context, string) ([]string, error) {
	return []string{"one", "stopped"}, nil
}

func (r *statisticsRepo) StatisticsDiskVersion(context.Context) ([2]time.Time, error) {
	return [2]time.Time{}, nil
}

func (r *statisticsRepo) StatisticsIncarnations(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

func TestCoarseWriteFailureKeepsMinuteHistory(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	point := appRuntime.ResourceSnapshot{CapturedAt: now}
	repo := &statisticsRepo{coarseError: errors.New("coarse unavailable")}
	service, err := NewService(repo, fixedMonitor{snapshot: point}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	if err := service.record(t.Context(), fullSample(point), 0); err != nil {
		t.Fatal(err)
	}
	legacy, err := service.History(t.Context())
	if err != nil || len(legacy) != 1 || !legacy[0].CapturedAt.Equal(now) || !repo.expiresAt.Equal(now.Add(24*time.Hour)) || repo.written != 1 {
		t.Fatalf("legacy samples=%+v expiry=%s coarse attempts=%d err=%v", legacy, repo.expiresAt, repo.written, err)
	}
}

func TestStatisticsRangeSeamAndIndependentCurrentReadings(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	point := appRuntime.ResourceSnapshot{CapturedAt: now.Add(-time.Minute), TotalCPUs: 8, Sessions: []appRuntime.SessionResources{
		{SessionID: "one", CPUPercent: 100, MemoryBytes: 300, UptimeSecond: 30},
		{SessionID: "one", CPUPercent: 25, MemoryBytes: 200, UptimeSecond: 10},
		{SessionID: "another-owner", CPUPercent: 999, MemoryBytes: 999},
	}}
	repo := &statisticsRepo{capture: point}
	service, err := NewService(repo, fixedMonitor{snapshot: point}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	for _, test := range []struct {
		rangeName string
		duration  time.Duration
		cadence   time.Duration
	}{
		{"1h", time.Hour, MinuteCadence}, {"6h", 6 * time.Hour, MinuteCadence}, {"24h", Retention, MinuteCadence},
		{"7d", 7 * Retention, CoarseCadence}, {"30d", LongRetention, CoarseCadence},
	} {
		t.Run(test.rangeName, func(t *testing.T) {
			period, ok := ParseRange(test.rangeName)
			if !ok {
				t.Fatal("unknown range")
			}
			stats, err := service.Statistics(t.Context(), "owner", "one", period)
			if err != nil {
				t.Fatal(err)
			}
			if repo.coarse != (test.cadence == CoarseCadence) || !repo.window.From.Equal(now.Add(-test.duration)) ||
				stats.Compute.CadenceSeconds != int64(test.cadence.Seconds()) || repo.overlay != "one" {
				t.Fatalf("read range %+v coarse=%v overlay=%q", repo.window, repo.coarse, repo.overlay)
			}
			if stats.Compute.State != "live" || stats.Filesystem.State != "live" || stats.SandboxDisk.State != "stale" ||
				stats.SandboxDisk.LastGoodAt == nil || !stats.SandboxDisk.LastGoodAt.Equal(point.CapturedAt.Add(-DiskCadence)) {
				t.Fatalf("independent series states: %+v %+v %+v", stats.Compute.StreamState, stats.Filesystem.StreamState, stats.SandboxDisk.StreamState)
			}
			first := stats.Sandboxes[0]
			if len(stats.Sandboxes) != 2 || first.Compute == nil || *first.Compute.VCPU != 1.25 || *first.Compute.MemoryBytes != 500 || first.Compute.UptimeSeconds != 30 ||
				first.Disk == nil || first.Disk.Bytes == nil || *first.Disk.Bytes != 20 || stats.Sandboxes[1].Compute != nil {
				t.Fatalf("sandbox rows = %+v", stats.Sandboxes)
			}
		})
	}
	period, _ := ParseRange("1h")
	if _, err := service.Statistics(t.Context(), "owner", "another-owner", period); err != nil || repo.overlay != "" {
		t.Fatalf("escaped owner overlay = %q, err=%v", repo.overlay, err)
	}
}
