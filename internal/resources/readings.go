package resources

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"
)

// Readings are the latest observations without any history.
type Readings struct {
	Compute     *ComputePoint
	Filesystem  StreamState
	Disk        *FilesystemUsage
	SandboxDisk StreamState
	Sandboxes   []SandboxReading
}

// Readings reads the latest observations. It costs a few indexed reads,
// unlike Statistics, which also reads every graph.
func (s *Service) Readings(ctx context.Context, owner string) (Readings, error) {
	to := s.now().UTC()
	latest := statisticsReadings{from: to, to: to}
	var ids []string
	var filesystem, sandboxDisk StreamState
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() (err error) {
		ids, err = s.repository.StatisticsSandboxIDs(ctx, owner)
		return err
	})
	group.Go(func() error { return s.readCurrentCompute(ctx, &latest) })
	group.Go(func() (err error) {
		filesystem, err = latest.filesystem.loadLatest(ctx, s.repository, FilesystemStream, to, MinuteCadence)
		return err
	})
	group.Go(func() (err error) {
		sandboxDisk, err = latest.sandboxDisk.loadLatest(ctx, s.repository, SandboxDiskStream, to, DiskCadence)
		return err
	})
	if err := group.Wait(); err != nil {
		return Readings{}, err
	}
	readings := Readings{Filesystem: filesystem, Disk: latest.filesystem.latest.Filesystem, SandboxDisk: sandboxDisk,
		Sandboxes: sandboxReadings(ids, latest.current.Sandboxes, latest.sandboxDisk.latest.Sandboxes)}
	if point := latest.current.Point; !point.At.IsZero() {
		point.Unusable = !point.Usable()
		readings.Compute = &point
	}
	return readings, nil
}

func (readings *diskStatisticsReadings) loadLatest(ctx context.Context, repo StatisticsRepository, stream DiskStream, to time.Time, cadence time.Duration) (StreamState, error) {
	latest, failure, err := repo.LatestStatisticsDisk(ctx, stream, to.Add(-LongRetention), to)
	readings.latest = latest
	return streamState(latest.At, failure, to, cadence), err
}

// Usable is ComputePoint.Usable for the readings of one sandbox.
func (c SandboxCompute) Usable() bool {
	return c.VCPU != nil && c.MemoryBytes != nil && c.CPUCoverage.sufficient() && c.MemoryCoverage.sufficient()
}

// RestartedAfter reports that the Manager restarted between two points
// without a clean handover: no line joins them.
func (point ComputePoint) RestartedAfter(previous ComputePoint) bool {
	return previous.ManagerGeneration != 0 && point.ManagerGeneration != 0 && previous.ManagerGeneration != point.ManagerGeneration &&
		(!previous.CollectorShutdown || point.ManagerGeneration != previous.ManagerGeneration+1)
}
