package resources

import (
	"context"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"golang.org/x/sync/errgroup"
)

func (s *Service) Statistics(ctx context.Context, owner, sandbox string, period Range) (Statistics, error) {
	ids, err := s.repository.StatisticsSandboxIDs(ctx, owner)
	if err != nil {
		return Statistics{}, err
	}
	if !containsSandbox(ids, sandbox) {
		sandbox = ""
	}
	readings, err := s.readStatistics(ctx, period, sandbox)
	if err != nil {
		return Statistics{}, err
	}
	return readings.assemble(ids), nil
}

func (s *Service) DiskVersion(ctx context.Context) ([2]time.Time, error) {
	return s.repository.StatisticsDiskVersion(ctx)
}

type statisticsReadings struct {
	compute                 HistorySeries[ComputePoint]
	current                 ComputeSample
	filesystem, sandboxDisk diskStatisticsReadings
	from, to                time.Time
}

type diskStatisticsReadings struct {
	series HistorySeries[DiskPoint]
	latest DiskObservation
}

func (s *Service) readStatistics(ctx context.Context, period Range, sandbox string) (statisticsReadings, error) {
	to := s.now().UTC()
	from := to.Add(-period.Duration)
	readings := statisticsReadings{from: from, to: to}
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return s.readComputeHistory(ctx, &readings, period.Coarse, sandbox) })
	group.Go(func() error { return s.readCurrentCompute(ctx, &readings) })
	group.Go(func() error {
		return readings.filesystem.load(ctx, s.repository, FilesystemStream, GraphWindow(from, to, MinuteCadence), "")
	})
	group.Go(func() error {
		return readings.sandboxDisk.load(ctx, s.repository, SandboxDiskStream, GraphWindow(from, to, DiskCadence), sandbox)
	})
	err := group.Wait()
	return readings, err
}

func (s *Service) readComputeHistory(ctx context.Context, readings *statisticsReadings, coarse bool, sandbox string) error {
	cadence := MinuteCadence
	if coarse {
		cadence = CoarseCadence
	}
	window := GraphWindow(readings.from, readings.to, cadence)
	points, err := s.repository.StatisticsCompute(ctx, window, coarse, sandbox)
	readings.compute = newSeries(points, window)
	return err
}

func (s *Service) readCurrentCompute(ctx context.Context, readings *statisticsReadings) error {
	from := readings.to.Add(-Retention)
	current, err := s.repository.LatestStatisticsCompute(ctx, from, readings.to)
	if err != nil {
		return err
	}
	legacyFrom := maxTime(from, current.Point.At.Add(time.Millisecond))
	legacy, err := s.repository.LatestResourceSample(ctx, legacyFrom, readings.to)
	if err != nil {
		return err
	}
	if !legacy.CapturedAt.IsZero() {
		current = ComputeSample{Point: currentComputePoint(legacy), Sandboxes: groupSandboxCompute(legacy.Sessions)}
	}
	readings.current = current
	return nil
}

func (readings statisticsReadings) assemble(ids []string) Statistics {
	current := &readings.current.Point
	var lastGood, failure time.Time
	current.Unusable = !current.Usable()
	if !current.Unusable {
		lastGood = current.At
	} else {
		failure = current.At
	}
	for i := range readings.compute.Points {
		point := &readings.compute.Points[i]
		point.Unusable = !point.Usable()
		if point.SandboxCPUCoverage != nil || point.SandboxRAMCoverage != nil {
			point.SandboxUnusable = !point.sandboxUsable()
		}
		if !point.Unusable && current.Unusable {
			lastGood = point.At
		}
	}
	if current.At.IsZero() {
		current = nil
	}
	readings.compute.StreamState = streamState(lastGood, failure, readings.to, MinuteCadence)
	return Statistics{
		From: readings.from, To: readings.to, Compute: readings.compute,
		Filesystem: readings.filesystem.series, SandboxDisk: readings.sandboxDisk.series,
		CurrentCompute: current, CurrentDisk: readings.filesystem.latest.Filesystem,
		SharedDisk: readings.sandboxDisk.latest.Shared, UnknownDisk: readings.sandboxDisk.latest.UnknownObjects,
		Sandboxes: sandboxReadings(ids, readings.current.Sandboxes, readings.sandboxDisk.latest.Sandboxes),
	}
}

func currentComputePoint(current appRuntime.ResourceSnapshot) ComputePoint {
	return ComputePoint{
		At: current.CapturedAt, CPUs: current.TotalCPUs, MemoryTotal: current.TotalMemoryBytes,
		CPUPercent: &current.RunningContainersCPUPercent, MemoryBytes: &current.RunningContainersMemoryBytes,
	}
}

func (readings *diskStatisticsReadings) load(ctx context.Context, repo StatisticsRepository, stream DiskStream, window SeriesWindow, sandbox string) error {
	var points []DiskPoint
	if stream != SandboxDiskStream || sandbox != "" {
		var err error
		points, err = repo.StatisticsDisk(ctx, window, stream, sandbox)
		if err != nil {
			return err
		}
	}
	latest, failure, err := repo.LatestStatisticsDisk(ctx, stream, window.To.Add(-LongRetention), window.To)
	readings.latest = latest
	readings.series = newSeries(points, window)
	readings.series.StreamState = streamState(latest.At, failure, window.To, window.Cadence)
	return err
}

func newSeries[T any](points []T, window SeriesWindow) HistorySeries[T] {
	if points == nil {
		points = []T{}
	}
	return HistorySeries[T]{Points: points, CadenceSeconds: int64(window.Cadence.Seconds()), StepSeconds: int64((window.Step + time.Second - 1) / time.Second)}
}

func streamState(lastGood, lastFailure, now time.Time, cadence time.Duration) StreamState {
	if lastGood.IsZero() {
		return StreamState{State: "unavailable"}
	}
	state := "live"
	if lastFailure.After(lastGood) || now.Sub(lastGood) > cadence*2 {
		state = "stale"
	}
	return StreamState{State: state, LastGoodAt: &lastGood}
}

func containsSandbox(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func groupSandboxCompute(containers []appRuntime.SessionResources) map[string]*SandboxCompute {
	compute := make(map[string]*SandboxCompute)
	for _, container := range containers {
		group := compute[container.SessionID]
		if group == nil {
			group = &SandboxCompute{VCPU: new(float64), MemoryBytes: new(uint64)}
			compute[container.SessionID] = group
		}
		*group.VCPU += container.CPUPercent / 100
		*group.MemoryBytes += container.MemoryBytes
		group.UptimeSeconds = max(group.UptimeSeconds, container.UptimeSecond)
	}
	return compute
}

func sandboxReadings(ids []string, compute map[string]*SandboxCompute, usage []SandboxDiskUsage) []SandboxReading {
	disk := make(map[string]*AttributedUsage, len(usage))
	for _, reading := range usage {
		disk[reading.SandboxID] = &reading.AttributedUsage
	}
	rows := make([]SandboxReading, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, SandboxReading{ID: id, Compute: compute[id], Disk: disk[id]})
	}
	return rows
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
