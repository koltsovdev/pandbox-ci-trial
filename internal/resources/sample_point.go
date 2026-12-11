package resources

import (
	"math"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (s *resourceSampler) point(now time.Time) ComputeSample {
	return s.samplePoint(now, nil)
}

func (s *resourceSampler) samplePoint(now time.Time, ranks *resourceRanks) ComputeSample {
	s.mu.Lock()
	defer s.mu.Unlock()

	sample := ComputeSample{Point: ComputePoint{At: now.UTC()}, ranks: ranks}
	if s.inventory.ObservedAt.IsZero() {
		return sample
	}
	sample.Point.InventoryAt = s.inventory.ObservedAt.UTC()
	sample.Point.CPUs = s.inventory.CPUs
	sample.Point.MemoryTotal = s.inventory.MemoryBytes
	sample.Point.CPUCoverage = &MetricCoverage{Expected: len(s.containers)}
	sample.Point.MemoryCoverage = &MetricCoverage{Expected: len(s.containers)}
	sample.Sandboxes = make(map[string]*SandboxCompute)
	inventoryFresh := now.Sub(s.inventory.ObservedAt) <= inventoryMaxAge
	for _, entry := range s.containers {
		row := sample.expectSandbox(entry.container.SessionID)
		if inventoryFresh {
			sample.observeContainer(entry, row, now)
		}
	}
	if sample.Point.CPUPercent != nil && sample.Point.CPUs > 0 {
		*sample.Point.CPUPercent = math.Min(100, *sample.Point.CPUPercent/float64(sample.Point.CPUs))
	}
	if inventoryFresh && len(s.containers) == 0 {
		sample.Point.CPUPercent, sample.Point.MemoryBytes = new(float64), new(uint64)
	}
	return sample
}

func (sample *ComputeSample) expectSandbox(id string) *SandboxCompute {
	if id == "" {
		return nil
	}
	row := sample.Sandboxes[id]
	if row == nil {
		row = &SandboxCompute{CPUCoverage: &MetricCoverage{}, MemoryCoverage: &MetricCoverage{}}
		sample.Sandboxes[id] = row
	}
	row.CPUCoverage.Expected++
	row.MemoryCoverage.Expected++
	return row
}

func (sample *ComputeSample) observeContainer(entry *containerReading, row *SandboxCompute, now time.Time) {
	cpuKnown, memoryKnown := freshMetric(entry.cpuAt, now), freshMetric(entry.memoryAt, now)
	if sample.ranks != nil {
		sample.ranks.add(entry, cpuKnown, memoryKnown)
	}
	if cpuKnown {
		addMetric(&sample.Point.CPUPercent, sample.Point.CPUCoverage, entry.cpu, entry.cpuAt, now)
	}
	if memoryKnown {
		addMetric(&sample.Point.MemoryBytes, sample.Point.MemoryCoverage, entry.memory, entry.memoryAt, now)
	}
	if row == nil {
		return
	}

	legacy := appRuntime.SessionResources{SessionID: entry.container.SessionID, ContainerID: entry.container.ID,
		Status: entry.container.Status, UptimeSecond: entry.uptime(now)}
	row.UptimeSeconds = max(row.UptimeSeconds, legacy.UptimeSecond)
	if cpuKnown {
		addMetric(&row.VCPU, row.CPUCoverage, entry.cpu/100, entry.cpuAt, now)
		legacy.CPUPercent = entry.cpu
	}
	if memoryKnown {
		addMetric(&row.MemoryBytes, row.MemoryCoverage, entry.memory, entry.memoryAt, now)
		legacy.MemoryBytes = entry.memory
	}
	sample.sessions = append(sample.sessions, legacy)
}

func (entry *containerReading) uptime(now time.Time) int64 {
	start := entry.startedAt
	if start.IsZero() {
		start = entry.approximateStart
	}
	if start.IsZero() {
		return 0
	}
	return int64(max(0, now.Sub(start)) / time.Second)
}

func freshMetric(at, now time.Time) bool {
	return !at.IsZero() && now.Sub(at) <= resourceMaxAge
}

func addMetric[T float64 | uint64](sum **T, coverage *MetricCoverage, value T, at, now time.Time) {
	if *sum == nil {
		*sum = new(T)
	}
	**sum += value
	coverage.Known++
	if coverage.OldestObservedAt.IsZero() || at.Before(coverage.OldestObservedAt) {
		coverage.OldestObservedAt = at.UTC()
		age := int64(max(0, now.Sub(at)) / time.Second)
		coverage.AgeSeconds = &age
	}
	if at.After(coverage.LatestObservedAt) {
		coverage.LatestObservedAt = at.UTC()
	}
}
