package resources

import (
	"context"
	"sync"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	resourceInterval       = 40 * time.Second
	resourceSeed           = 4 * time.Second
	resourceDeadline       = 3 * time.Second
	resourceMaxAge         = 85 * time.Second
	inventoryPeriod        = 10 * time.Second
	inventoryMaxAge        = 30 * time.Second
	resourceWorkers        = 4
	dispatchTick           = 25 * time.Millisecond
	maxInitialSpacing      = time.Second
	failureBackoffBase     = 5 * time.Second
	maxFailureBackoffSteps = 4
)

type resourceSampler struct {
	source       appRuntime.ResourceSampling
	incarnations func(context.Context, []string) (map[string]string, error)

	mu           sync.Mutex
	inventory    appRuntime.ResourceInventory
	containers   map[string]*containerReading
	nextDispatch time.Time
}

type containerReading struct {
	container          appRuntime.ResourceContainer
	due, dispatchedAt  time.Time
	busy               bool
	failures           int
	baseline           appRuntime.ResourceCounters
	baselineAt         time.Time
	cpuBaseReadAt      time.Time
	cpuBaseDispatchAt  time.Time
	baselineDispatchAt time.Time
	startedAt          time.Time
	approximateStart   time.Time
	cpuAt, memoryAt    time.Time
	cpu                float64
	memory             uint64
}

func newResourceSampler(source appRuntime.ResourceSampling) *resourceSampler {
	return &resourceSampler{source: source, containers: make(map[string]*containerReading)}
}

func (s *resourceSampler) run(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Go(func() { s.runInventory(ctx) })

	jobs := make(chan *containerReading)
	for range resourceWorkers {
		workers.Go(func() { s.runWorker(ctx, jobs) })
	}
	ticker := time.NewTicker(dispatchTick)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case now := <-ticker.C:
			s.dispatch(now, jobs)
		}
	}
	close(jobs)
	workers.Wait()
}

func (s *resourceSampler) runWorker(ctx context.Context, jobs <-chan *containerReading) {
	for job := range jobs {
		readCtx, cancel := context.WithTimeout(ctx, resourceDeadline)
		counters, err := s.source.ReadResourceCounters(readCtx, job.container.ID)
		cancel()
		s.finish(job, time.Now(), counters, err)
	}
}

func resourceSpacing(count int) time.Duration {
	return max(dispatchTick, min(maxInitialSpacing, resourceInterval/time.Duration(max(count, 1))))
}

func (s *resourceSampler) dispatch(now time.Time, jobs chan<- *containerReading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.nextDispatch) || s.inventory.ObservedAt.IsZero() || now.Sub(s.inventory.ObservedAt) > inventoryMaxAge {
		return
	}
	var next *containerReading
	for _, entry := range s.containers {
		if entry.busy || entry.due.After(now) {
			continue
		}
		if next == nil || entry.due.Before(next.due) {
			next = entry
		}
	}
	if next == nil {
		return
	}
	select {
	case jobs <- next:
		next.busy, next.dispatchedAt = true, now
		// A second paced slot lets a new container establish its CPU pair
		// while the rest of the inventory takes its first observation.
		s.nextDispatch = now.Add(max(dispatchTick, resourceSpacing(len(s.containers))/2))
	default:
		// No worker is available. Only the current inventory has pending work.
	}
}

func (s *resourceSampler) finish(entry *containerReading, now time.Time, sample appRuntime.ResourceCounters, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.containers[entry.container.ID] != entry {
		return
	}
	entry.busy = false
	if err != nil || sample.ReadAt.IsZero() || !sample.HasCPU && sample.MemoryBytes == nil {
		if err == nil {
			entry.baseline = appRuntime.ResourceCounters{}
			entry.cpuAt, entry.memoryAt = time.Time{}, time.Time{}
		}
		entry.failures = min(entry.failures+1, maxFailureBackoffSteps)
		entry.due = now.Add(failureBackoffBase << (entry.failures - 1))
		return
	}

	entry.observe(now, sample)
}

func (entry *containerReading) observe(now time.Time, sample appRuntime.ResourceCounters) {
	entry.failures = 0
	entry.due = entry.dispatchedAt.Add(resourceInterval)
	if sample.MemoryBytes != nil {
		entry.memory, entry.memoryAt = *sample.MemoryBytes, now
	}
	if !sample.HasCPU {
		entry.baseline = appRuntime.ResourceCounters{}
		entry.cpuAt = time.Time{}
		entry.due = now.Add(resourceSeed)
		return
	}
	previous := entry.baseline
	elapsed := sample.ReadAt.Sub(previous.ReadAt)
	if previous.HasCPU && elapsed > 0 && elapsed <= resourceMaxAge &&
		now.Sub(entry.baselineAt) <= resourceMaxAge && sample.CPUTime >= previous.CPUTime &&
		sample.SystemTime >= previous.SystemTime {
		entry.cpu = float64(sample.CPUTime-previous.CPUTime) / float64(elapsed) * 100
		entry.cpuAt = now
		entry.cpuBaseReadAt, entry.cpuBaseDispatchAt = previous.ReadAt, entry.baselineDispatchAt
	} else {
		entry.cpuAt = time.Time{}
		entry.due = now.Add(resourceSeed)
	}
	entry.baseline, entry.baselineAt, entry.baselineDispatchAt = sample, now, entry.dispatchedAt
}
