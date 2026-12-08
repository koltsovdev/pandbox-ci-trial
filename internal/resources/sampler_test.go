package resources

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestCachedResourceCoverageSurvivesTimeoutResetAndChurn(t *testing.T) {
	start := time.Now()
	repo := &statisticsRepo{}
	service, err := NewService(repo, fixedMonitor{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s := service.sampler
	containers := []appRuntime.ResourceContainer{
		{ID: "stable", SessionID: "sandbox", Incarnation: "first"},
		{ID: "slow", SessionID: "sandbox", Incarnation: "first"},
		{ID: "foreign"},
	}
	discover := func(at time.Time) {
		s.replaceInventory(appRuntime.ResourceInventory{
			EngineID: "engine", CPUs: 4, MemoryBytes: 64 << 30, ObservedAt: at, Containers: slices.Clone(containers),
		}, at)
	}
	discover(start)
	finish := func(id string, offset time.Duration, cpu uint64, ram uint64) {
		at := start.Add(offset)
		entry := s.containers[id]
		entry.dispatchedAt = at
		s.finish(entry, at, appRuntime.ResourceCounters{ReadAt: at, CPUTime: cpu, HasCPU: true, MemoryBytes: &ram}, nil)
	}
	finish("stable", time.Second, 10, 100)
	s.finish(s.containers["slow"], start.Add(2*time.Second), appRuntime.ResourceCounters{}, context.DeadlineExceeded)
	finish("foreign", time.Second, 20, 200)
	finish("stable", 5*time.Second, uint64(2*time.Second)+10, 100)
	finish("foreign", 5*time.Second, 20, 200)

	now := start.Add(6 * time.Second)
	service.now = func() time.Time { return now }
	if err := service.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	point := repo.computeWrites[0]
	assertCoverage(t, point.Point.CPUCoverage, 2, 3)
	assertCoverage(t, point.Point.MemoryCoverage, 2, 3)
	assertCoverage(t, point.Sandboxes["sandbox"].CPUCoverage, 1, 2)
	if *point.Point.CPUPercent != 12.5 || *point.Sandboxes["sandbox"].VCPU != .5 || *point.Point.MemoryBytes != 300 ||
		len(repo.samples) != 0 || repo.written != 0 {
		t.Fatalf("partial compute was treated as a legacy total: %+v", point)
	}
	select {
	case <-service.Saved():
	default:
		t.Fatal("missing notification for saved partial point")
	}

	finish("slow", 8*time.Second, 2000, 300)
	seed := s.point(start.Add(8 * time.Second))
	assertCoverage(t, seed.Point.CPUCoverage, 2, 3)
	assertCoverage(t, seed.Point.MemoryCoverage, 3, 3)
	finish("slow", 12*time.Second, 2000, 300)
	complete := s.point(start.Add(12 * time.Second))
	if snapshot, ok := complete.legacySnapshot(); !ok || len(snapshot.Sessions) != 2 || snapshot.RunningContainersMemoryBytes != 600 {
		t.Fatalf("expected complete legacy snapshot: %+v, %v", snapshot, ok)
	}
	finish("stable", 15*time.Second, 1, 120)
	reset := s.point(start.Add(15 * time.Second))
	assertCoverage(t, reset.Point.CPUCoverage, 2, 3)
	assertCoverage(t, reset.Point.MemoryCoverage, 3, 3)

	staleJob := s.containers["slow"]
	containers[0].Incarnation = "second"
	containers[1] = appRuntime.ResourceContainer{ID: "replacement", SessionID: "sandbox", Incarnation: "second"}
	discover(start.Add(21 * time.Second))
	s.finish(staleJob, start.Add(22*time.Second), appRuntime.ResourceCounters{ReadAt: start, HasCPU: true}, nil)
	churn := s.point(start.Add(22 * time.Second))
	assertCoverage(t, churn.Sandboxes["sandbox"].CPUCoverage, 0, 2)
	assertCoverage(t, churn.Point.MemoryCoverage, 1, 3)

	outage := s.point(start.Add(22*time.Second + inventoryMaxAge))
	assertCoverage(t, outage.Point.CPUCoverage, 0, 3)
	assertCoverage(t, outage.Point.MemoryCoverage, 0, 3)
	if outage.Point.CPUPercent != nil || outage.Point.MemoryBytes != nil {
		t.Fatal("an expired inventory reported measured zero")
	}
}

func TestResourceSamplerFencesLateRestartDetectionAndEmptyStats(t *testing.T) {
	start := time.Now()
	s := newResourceSampler(nil)
	container := appRuntime.ResourceContainer{ID: "same", SessionID: "sandbox"}
	inventory := appRuntime.ResourceInventory{ObservedAt: start, Containers: []appRuntime.ResourceContainer{container}}
	s.replaceInventory(inventory, start)
	entry := s.containers["same"]
	for i := range 2 {
		at := start.Add(time.Duration(i*4) * time.Second)
		entry.dispatchedAt = at
		s.finish(entry, at, appRuntime.ResourceCounters{ReadAt: at, CPUTime: uint64(i + 1), HasCPU: true, MemoryBytes: new(uint64)}, nil)
	}
	if s.point(start.Add(5*time.Second)).Point.CPUPercent == nil {
		t.Fatal("paired counters should be ready")
	}
	inventory.ObservedAt = start.Add(5 * time.Second)
	inventory.Containers[0].StartedAt = start.Add(3 * time.Second)
	s.replaceInventory(inventory, inventory.ObservedAt)
	sample := s.point(inventory.ObservedAt)
	if sample.Point.CPUPercent != nil || sample.Point.MemoryBytes == nil || *sample.Point.MemoryBytes != 0 {
		t.Fatalf("late restart should only invalidate the pre-start CPU pair: %+v", sample.Point)
	}
	s.finish(entry, start.Add(6*time.Second), appRuntime.ResourceCounters{}, nil)
	sample = s.point(start.Add(6 * time.Second))
	if sample.Point.CPUPercent != nil || sample.Point.MemoryBytes != nil || entry.baseline.HasCPU {
		t.Fatal("empty stats must invalidate cached counters and values")
	}
}

func TestEngineCapacityUsesOnlyFreshInventory(t *testing.T) {
	now := time.Now()
	service := Service{sampler: newResourceSampler(nil), now: func() time.Time { return now }}
	if service.EngineCapacity() != nil {
		t.Fatal("capacity exists before sampling")
	}
	service.sampler.replaceInventory(appRuntime.ResourceInventory{ObservedAt: now, CPUs: 4, MemoryBytes: 8 << 30}, now)
	if capacity := service.EngineCapacity(); capacity == nil || capacity.CPUs != 4 || capacity.MemoryBytes != 8<<30 {
		t.Fatalf("capacity = %+v", capacity)
	}
	now = now.Add(inventoryMaxAge + time.Millisecond)
	if service.EngineCapacity() != nil {
		t.Fatal("stale inventory exposed as capacity")
	}
}

func TestCoverageObservationTimesAdvanceAtTheSameCachePhase(t *testing.T) {
	start := time.Date(2026, 11, 22, 1, 56, 0, 0, time.UTC)
	s := newResourceSampler(nil)
	for minute := range 2 {
		at := start.Add(time.Duration(minute) * time.Minute)
		s.inventory = appRuntime.ResourceInventory{ObservedAt: at, CPUs: 10}
		oldest := at.Add(-39*time.Second - 500*time.Millisecond)
		latest := at.Add(-300 * time.Millisecond)
		for i := range 69 {
			id := fmt.Sprintf("container-%02d", i)
			observed := oldest.Add(time.Duration(i) * latest.Sub(oldest) / 68)
			s.containers[id] = &containerReading{cpuAt: observed, memoryAt: observed}
		}
		point := s.point(at).Point
		for _, coverage := range []*MetricCoverage{point.CPUCoverage, point.MemoryCoverage} {
			assertCoverage(t, coverage, 69, 69)
			if coverage.AgeSeconds == nil || *coverage.AgeSeconds != 39 || !coverage.OldestObservedAt.Equal(oldest) || !coverage.LatestObservedAt.Equal(latest) {
				t.Fatalf("coverage at %s = %+v", at, coverage)
			}
		}
	}
}

func TestResourceSamplerPacesOneHundredContainersUnderChurn(t *testing.T) {
	const count = 100
	start := time.Now()
	s := newResourceSampler(nil)
	inventory := appRuntime.ResourceInventory{CPUs: 8, MemoryBytes: 64 << 30}
	for index := range count {
		inventory.Containers = append(inventory.Containers, appRuntime.ResourceContainer{ID: fmt.Sprintf("container-%03d", index), SessionID: fmt.Sprintf("sandbox-%03d", index/2)})
	}
	jobs := make(chan *containerReading, resourceWorkers)
	finished := make(map[string]int)
	writes := make([]time.Duration, 0, 12)
	for tick := range 1401 {
		now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
		if tick%100 == 0 {
			inventory.ObservedAt = now
			if tick > 0 {
				index := tick / 100
				inventory.Containers[index].ID = fmt.Sprintf("replacement-%03d", index)
			}
			update := inventory
			update.Containers = slices.Clone(inventory.Containers)
			s.replaceInventory(update, now)
		}
		s.dispatch(now, jobs)
		if tick%2 == 0 {
			select {
			case job := <-jobs:
				id := job.container.ID
				finished[id]++
				s.finish(job, now, appRuntime.ResourceCounters{ReadAt: now, CPUTime: uint64(tick), HasCPU: true, MemoryBytes: new(uint64)}, nil)
			default:
			}
		}
		if tick%100 == 0 {
			started := time.Now()
			point := s.point(now)
			writes = append(writes, time.Since(started))
			if tick >= 600 && point.Point.CPUCoverage.Known < 95 {
				t.Fatalf("CPU coverage at tick %d: %+v", tick, point.Point.CPUCoverage)
			}
		}
	}
	slices.Sort(writes)
	var requests int
	for _, observations := range finished {
		requests += observations
	}
	t.Logf("100 containers with churn: %d one-shot reads, cache snapshot p95 %s", requests, writes[(len(writes)-1)*95/100])
}

func assertCoverage(t *testing.T, coverage *MetricCoverage, known, expected int) {
	t.Helper()
	if coverage == nil || coverage.Known != known || coverage.Expected != expected {
		t.Fatalf("coverage = %+v, want %d/%d", coverage, known, expected)
	}
}
