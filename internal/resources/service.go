package resources

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const Retention = 24 * time.Hour
const coarseWriteTimeout = 2 * time.Second

const (
	startupSampleWait   = 50 * time.Second
	startupSamplePoll   = 250 * time.Millisecond
	startupWriteBudget  = 3 * time.Second
	shutdownWriteBudget = 5 * time.Second
)

type Repository interface {
	StatisticsRepository
	InsertResourceSample(context.Context, appRuntime.ResourceSnapshot, time.Time) error
	ListResourceSamples(context.Context, time.Time) ([]appRuntime.ResourceSnapshot, error)
}

type Service struct {
	repository Repository
	runtime    appRuntime.ResourceMonitor
	sampler    *resourceSampler
	logger     *slog.Logger
	now        func() time.Time
	saved      chan struct{}
	lastUsage  managerUsage
}

type Runtime interface {
	appRuntime.ResourceMonitor
	appRuntime.ResourceSampling
}

func NewService(repository Repository, runtime Runtime, logger *slog.Logger) (*Service, error) {
	if repository == nil {
		return nil, errors.New("resource repository is required")
	}
	if runtime == nil {
		return nil, errors.New("resource monitor is required")
	}
	if logger == nil {
		return nil, errors.New("logger is required")
	}
	sampler := newResourceSampler(runtime)
	sampler.incarnations = repository.StatisticsIncarnations
	return &Service{repository: repository, runtime: runtime, sampler: sampler, logger: logger, now: time.Now, saved: make(chan struct{}, 1)}, nil
}

func (s *Service) Current(ctx context.Context) (appRuntime.ResourceSnapshot, error) {
	return s.runtime.ResourceSnapshot(ctx)
}

func (s *Service) EngineCapacity() *appRuntime.EngineCapacity {
	s.sampler.mu.Lock()
	defer s.sampler.mu.Unlock()
	inventory := s.sampler.inventory
	if inventory.ObservedAt.IsZero() || s.now().Sub(inventory.ObservedAt) > inventoryMaxAge || inventory.CPUs < 1 || inventory.MemoryBytes < 1 {
		return nil
	}
	return &appRuntime.EngineCapacity{CPUs: inventory.CPUs, MemoryBytes: inventory.MemoryBytes, ObservedAt: inventory.ObservedAt}
}

func (s *Service) History(ctx context.Context) ([]appRuntime.ResourceSnapshot, error) {
	return s.repository.ListResourceSamples(ctx, s.now().UTC().Add(-Retention))
}

func (s *Service) Collect(ctx context.Context) error {
	started := time.Now()
	sample := s.sampler.point(s.now())
	return s.record(ctx, sample, time.Since(started))
}

// Saved signals that a new compute point is available to the stream fan-out.
func (s *Service) Saved() <-chan struct{} { return s.saved }

func (s *Service) record(ctx context.Context, sample ComputeSample, duration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	point := sample.Point
	if sample.ranks != nil {
		s.logSample(ctx, sample, duration)
	}
	err := s.repository.InsertStatisticsCompute(ctx, sample, false)
	if err != nil && (sample.Point.CollectorShutdown || ctx.Err() != nil) {
		return err
	}
	if err == nil {
		if sample.ranks == nil {
			s.logSample(ctx, sample, duration)
		}
		select {
		case s.saved <- struct{}{}:
		default:
		}
	}
	if point.Usable() {
		coarseCtx, cancel := context.WithTimeout(ctx, coarseWriteTimeout)
		coarseErr := s.repository.InsertStatisticsCompute(coarseCtx, sample, true)
		cancel()
		if coarseErr != nil && !errors.Is(coarseErr, context.Canceled) {
			s.logger.Warn("store coarse statistics point", "error", coarseErr)
		}
	}
	if snapshot, complete := sample.legacySnapshot(); complete {
		legacyErr := s.repository.InsertResourceSample(ctx, snapshot, point.At.Add(Retention))
		coarseCtx, cancel := context.WithTimeout(ctx, coarseWriteTimeout)
		defer cancel()
		if coarseErr := s.repository.InsertCoarseResourceSample(coarseCtx, snapshot); coarseErr != nil && !errors.Is(coarseErr, context.Canceled) {
			s.logger.Warn("store coarse resource sample", "error", coarseErr)
		}
		err = errors.Join(err, legacyErr)
	}
	return err
}

func (s *Service) logSample(ctx context.Context, sample ComputeSample, duration time.Duration) {
	point := sample.Point
	attrs := []slog.Attr{
		slog.String("event", "engine_resources"), slog.String("scope", "engine_host"), slog.Time("captured_at", point.At),
		slog.Int("engine_cpus", point.CPUs), slog.Int64("engine_memory_bytes", point.MemoryTotal),
		slog.Int("running_sessions", len(sample.sessions)), slog.Int64("sample_duration_ms", duration.Milliseconds()),
		slog.Bool("usable", point.Usable()),
	}
	if point.CPUPercent != nil {
		attrs = append(attrs, slog.Float64("running_containers_cpu_percent", *point.CPUPercent))
	}
	if point.MemoryBytes != nil {
		attrs = append(attrs, slog.Uint64("running_containers_memory_bytes", *point.MemoryBytes))
	}
	attrs = appendCoverageLog(attrs, "cpu_coverage", point.CPUCoverage)
	attrs = appendCoverageLog(attrs, "memory_coverage", point.MemoryCoverage)
	if point.CollectorShutdown {
		attrs = append(attrs, slog.Bool("collector_shutdown", true))
	}
	if sample.ranks != nil {
		ctx = observability.WithGELFTransportDiagnostics(ctx)
		attrs = sample.ranks.logAttrs(attrs, point.At)
		attrs = append(attrs, slog.Uint64("manager_generation", point.ManagerGeneration))
		if !point.InventoryAt.IsZero() {
			attrs = append(attrs, slog.Time("inventory_observed_at", point.InventoryAt))
		}
		attrs = append(attrs, slog.Time("export_requested_at", time.Now().UTC()))
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "Engine resources sampled", attrs...)
}

func appendCoverageLog(attrs []slog.Attr, field string, coverage *MetricCoverage) []slog.Attr {
	if coverage == nil {
		return attrs
	}
	attrs = append(attrs, slog.Int(field+"_known", coverage.Known), slog.Int(field+"_expected", coverage.Expected))
	if coverage.AgeSeconds != nil {
		attrs = append(attrs, slog.Int64(field+"_age_seconds", *coverage.AgeSeconds))
	}
	if !coverage.OldestObservedAt.IsZero() {
		attrs = append(attrs, slog.Time(field+"_oldest_observed_at", coverage.OldestObservedAt), slog.Time(field+"_latest_observed_at", coverage.LatestObservedAt))
	}
	return attrs
}

func (sample ComputeSample) legacySnapshot() (appRuntime.ResourceSnapshot, bool) {
	point := sample.Point
	if point.CPUPercent == nil || point.MemoryBytes == nil || point.CPUCoverage == nil || point.MemoryCoverage == nil ||
		point.CPUCoverage.Known != point.CPUCoverage.Expected || point.MemoryCoverage.Known != point.MemoryCoverage.Expected {
		return appRuntime.ResourceSnapshot{}, false
	}
	sessions := sample.sessions
	if sessions == nil {
		sessions = []appRuntime.SessionResources{}
	}
	return appRuntime.ResourceSnapshot{CapturedAt: point.At, TotalCPUs: point.CPUs, TotalMemoryBytes: point.MemoryTotal,
		RunningContainersCPUPercent: *point.CPUPercent, RunningContainersMemoryBytes: *point.MemoryBytes,
		RunningSessions: len(sessions), Sessions: sessions}, true
}

func (s *Service) RunCollector(ctx context.Context, interval time.Duration, generation uint64) {
	if interval <= 0 {
		interval = time.Minute
	}
	ctx, cancel := context.WithCancel(ctx)
	s.lastUsage = readManagerUsage()
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		s.sampler.run(ctx)
	}()
	defer func() { cancel(); <-samplerDone }()
	timer := time.NewTimer(nextCollectionDelay(interval))
	defer timer.Stop()
	startup := time.NewTicker(startupSamplePoll)
	defer startup.Stop()
	startupTick := startup.C
	deadline := time.Now().Add(startupSampleWait)
	for {
		select {
		case <-ctx.Done():
			return
		case <-startupTick:
			if s.collectStartup(ctx, generation, deadline) {
				startup.Stop()
				startupTick = nil
			}
		case <-timer.C:
			s.collectPeriodic(ctx, generation)
			timer.Reset(nextCollectionDelay(interval))
		}
	}
}

func nextCollectionDelay(interval time.Duration) time.Duration {
	now := time.Now()
	return now.Truncate(interval).Add(interval).Sub(now)
}

func (s *Service) collectPeriodic(ctx context.Context, generation uint64) {
	started := time.Now()
	collectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ranks := resourceRanks{started: started}
	sample := s.sampler.samplePoint(s.now(), &ranks)
	sample.Point.ManagerGeneration = generation
	usage := readManagerUsage()
	ranks.manager = usage.deltaAttrs(s.lastUsage)
	s.lastUsage = usage
	ranks.completed = time.Now()
	s.recordCollectorPoint(collectCtx, sample, started)
}

func (s *Service) collectStartup(ctx context.Context, generation uint64, deadline time.Time) bool {
	started := time.Now()
	sample := s.collectorPoint(generation)
	if !sample.Point.Usable() && started.Before(deadline) {
		return false
	}
	collectCtx, cancel := context.WithTimeout(ctx, startupWriteBudget)
	defer cancel()
	s.recordCollectorPoint(collectCtx, sample, started)
	return true
}

// CollectFinal writes the last usable cache snapshot while the shutting-down
// Manager still has mutation authority. No Docker reads are started here.
func (s *Service) CollectFinal(ctx context.Context, generation uint64) {
	if ctx.Err() != nil {
		return
	}
	started := time.Now()
	sample := s.collectorPoint(generation)
	if !sample.Point.Usable() {
		return
	}
	sample.Point.CollectorShutdown = true
	collectCtx, cancel := context.WithTimeout(ctx, shutdownWriteBudget)
	defer cancel()
	s.recordCollectorPoint(collectCtx, sample, started)
}

func (s *Service) collectorPoint(generation uint64) ComputeSample {
	sample := s.sampler.point(s.now())
	sample.Point.ManagerGeneration = generation
	return sample
}

func (s *Service) recordCollectorPoint(ctx context.Context, sample ComputeSample, started time.Time) {
	if err := s.record(ctx, sample, time.Since(started)); err != nil && !errors.Is(err, context.Canceled) {
		s.logger.Warn("collect resource sample", "error", err)
	}
}
