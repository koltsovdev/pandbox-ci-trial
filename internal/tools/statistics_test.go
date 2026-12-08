package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/storage"
)

type testStatisticsProbes struct {
	filesystem func() (resources.FilesystemUsage, error)
	sandbox    func(context.Context) (resources.DiskObservation, error)
}

func (p testStatisticsProbes) FilesystemUsage() (resources.FilesystemUsage, error) {
	if p.filesystem != nil {
		return p.filesystem()
	}
	return resources.FilesystemUsage{}, errors.New("unexpected probe")
}

func (p testStatisticsProbes) SandboxUsage(ctx context.Context) (resources.DiskObservation, error) {
	return p.sandbox(ctx)
}

type statisticsTestRepository struct {
	storageTestRepository
	samples chan resources.DiskObservation
}

func (r *statisticsTestRepository) InsertStatisticsDisk(_ context.Context, observation resources.DiskObservation) error {
	r.samples <- observation
	return nil
}

func TestRunFilesystemStatistics(t *testing.T) {
	now := time.Date(2026, 11, 21, 8, 0, 0, 0, time.FixedZone("worker", 3600))
	usage := resources.FilesystemUsage{TotalBytes: 100, UsedBytes: 60, AvailableBytes: 30}
	for _, test := range []struct {
		name string
		lost bool
		err  error
	}{
		{name: "writes measured bytes"},
		{name: "writes failure without bytes", err: errors.New("statfs unavailable")},
		{name: "skips probing after losing ownership", lost: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &statisticsTestRepository{samples: make(chan resources.DiskObservation, 1)}
			probed := false
			probes := testStatisticsProbes{filesystem: func() (resources.FilesystemUsage, error) {
				probed = true
				return usage, test.err
			}}
			worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &builderStub{}, WorkerConfig{Statistics: probes})
			if err != nil {
				t.Fatal(err)
			}
			worker.now = func() time.Time { return now }
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if test.lost {
				worker.retentionOwnershipLost.Store(true)
				cancel()
				worker.runFilesystemStatistics(ctx)
				if probed || len(repository.samples) != 0 {
					t.Fatal("worker probed or stored filesystem data after losing ownership")
				}
				return
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				worker.runFilesystemStatistics(ctx)
			}()
			defer func() { cancel(); <-done }()
			select {
			case sample := <-repository.samples:
				if !probed || sample.Stream != resources.FilesystemStream || sample.At != now.UTC() || sample.Failed != (test.err != nil) {
					t.Fatalf("unexpected observation: %+v", sample)
				}
				if test.err != nil {
					if sample.Filesystem != nil {
						t.Fatalf("failure carried filesystem data: %+v", sample.Filesystem)
					}
				} else if sample.Filesystem == nil || *sample.Filesystem != usage {
					t.Fatalf("measured bytes were not stored: %+v", sample.Filesystem)
				}
			case <-ctx.Done():
				t.Fatal("filesystem observation was not stored")
			}
		})
	}
}

func TestStatisticsNarrowDiskUsesStorageAdmissionAndBudget(t *testing.T) {
	repository := &statisticsTestRepository{samples: make(chan resources.DiskObservation, 1)}
	manual := &storageTestCollector{started: make(chan struct{}, 1), release: make(chan struct{})}
	narrowStarted := make(chan time.Duration, 1)
	probes := testStatisticsProbes{sandbox: func(ctx context.Context) (resources.DiskObservation, error) {
		deadline, _ := ctx.Deadline()
		narrowStarted <- time.Until(deadline)
		return resources.DiskObservation{}, context.DeadlineExceeded
	}}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &builderStub{}, WorkerConfig{
		Storage: manual, Statistics: probes, PollEvery: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	clock := make(chan time.Time, 1)
	clock <- now
	worker.now = func() time.Time {
		at := <-clock
		clock <- at
		return at
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); worker.runStorageLoop(ctx) }()
	released := false
	defer func() {
		cancel()
		if !released {
			close(manual.release)
		}
		<-done
	}()
	select {
	case <-manual.started:
	case <-narrowStarted:
		t.Fatal("narrow measurement bypassed the pending manual initial measurement")
	case <-ctx.Done():
		t.Fatal("manual measurement never started")
	}
	close(manual.release)
	released = true
	for {
		repository.mu.Lock()
		completed, polls := repository.completed, repository.polls
		repository.mu.Unlock()
		if completed == 1 && polls > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("manual measurement never completed")
		case <-time.After(time.Millisecond):
		}
	}
	// The reading uses the same post-measurement cooldown as a manual request.
	select {
	case <-narrowStarted:
		t.Fatal("narrow measurement bypassed the cooldown")
	case <-time.After(10 * time.Millisecond):
	}
	<-clock
	clock <- now.Add(storageCooldownMin + time.Second)
	select {
	case budget := <-narrowStarted:
		if budget <= 0 || budget > sandboxDiskBudgetMin {
			t.Fatalf("invalid narrow disk budget %s", budget)
		}
	case <-ctx.Done():
		t.Fatal("narrow measurement never started after cooldown")
	}
	select {
	case sample := <-repository.samples:
		if !sample.Failed || sample.Stream != resources.SandboxDiskStream || sample.Filesystem != nil || len(sample.Sandboxes) != 0 {
			t.Fatalf("failed narrow sample = %+v", sample)
		}
	case <-ctx.Done():
		t.Fatal("narrow failure was not recorded")
	}
}

type statisticsStorageCollector func(context.Context) (storage.Snapshot, error)

func (c statisticsStorageCollector) Collect(ctx context.Context) (storage.Snapshot, error) {
	return c(ctx)
}

func TestSandboxDiskRefreshesAutomaticallyAfterSlowOrFailedNarrowScan(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		name := "slow narrow scan"
		if timeout {
			name = "full fallback after narrow timeout"
		}
		t.Run(name, func(t *testing.T) {
			testSandboxDiskRecovery(t, timeout)
		})
	}
}

func testSandboxDiskRecovery(t *testing.T, timeout bool) {
	t.Helper()
	const fullDuration = 113 * time.Second
	const engineDuration = 60 * time.Second
	const narrowDuration = 70 * time.Second
	now := time.Now().UTC()
	repository := &statisticsTestRepository{samples: make(chan resources.DiskObservation, 4)}
	fullCalls, narrowCalls := 0, 0
	var newSandbox bool
	reading := func() resources.DiskObservation {
		result := resources.DiskObservation{Stream: resources.SandboxDiskStream, At: now,
			Sandboxes: []resources.SandboxDiskUsage{{SandboxID: "existing", AttributedUsage: resources.AttributedUsage{Bytes: new(int64)}}}}
		if newSandbox {
			size := int64(4096)
			result.Sandboxes = append(result.Sandboxes, resources.SandboxDiskUsage{
				SandboxID: "new", AttributedUsage: resources.AttributedUsage{Bytes: &size},
			})
		}
		return result
	}
	collector := statisticsStorageCollector(func(context.Context) (storage.Snapshot, error) {
		fullCalls++
		now = now.Add(fullDuration)
		point := reading()
		return storage.Snapshot{SandboxDisk: &point, Sources: []storage.SourceState{{
			ID: storage.SourceEngineDisk, State: storage.Measured, DurationMS: engineDuration.Milliseconds(),
		}}}, nil
	})
	probes := testStatisticsProbes{sandbox: func(ctx context.Context) (resources.DiskObservation, error) {
		narrowCalls++
		deadline, ok := ctx.Deadline()
		budget := time.Until(deadline)
		const expectedBudget = 90 * time.Second
		if !ok || budget > expectedBudget || budget < expectedBudget-5*time.Second {
			t.Fatalf("narrow budget = %s, want %s from the %s Docker request", budget, expectedBudget, engineDuration)
		}
		if timeout {
			now = now.Add(expectedBudget)
			return resources.DiskObservation{}, context.DeadlineExceeded
		}
		now = now.Add(narrowDuration)
		return reading(), nil
	}}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &builderStub{}, WorkerConfig{Storage: collector, Statistics: probes})
	if err != nil {
		t.Fatal(err)
	}
	worker.now = func() time.Time { return now }
	var schedule storageLoopSchedule
	tick := func() { worker.measureScheduledStorage(t.Context(), repository, &schedule) }
	takePoint := func() resources.DiskObservation {
		t.Helper()
		select {
		case point := <-repository.samples:
			return point
		default:
			t.Fatal("expected a disk point")
			return resources.DiskObservation{}
		}
	}
	// This is the startup request. All subsequent measurements are scheduled.
	if err := repository.RequestStorageMeasurement(t.Context()); err != nil {
		t.Fatal(err)
	}
	tick()
	first := takePoint()
	if first.Failed || len(first.Sandboxes) != 1 || first.Sandboxes[0].SandboxID != "existing" || !first.At.Equal(now) {
		t.Fatalf("unexpected initial disk reading: %+v", first)
	}
	if got := schedule.notBefore.Sub(now); got != storageCooldown(fullDuration) {
		t.Fatalf("initial cooldown = %s", got)
	}

	newSandbox = true
	now = first.At.Add(resources.DiskCadence - time.Second)
	tick()
	if fullCalls != 1 || narrowCalls != 0 {
		t.Fatal("a second scan started before the first point's cadence elapsed")
	}
	now = now.Add(time.Second)
	tick()
	second := takePoint()
	if narrowCalls != 1 || fullCalls != 1 {
		t.Fatalf("first periodic pass used full=%d narrow=%d scans", fullCalls, narrowCalls)
	}
	if timeout {
		if !second.Failed || len(second.Sandboxes) != 0 || !second.At.Equal(now) {
			t.Fatalf("timeout produced a measurement: %+v", second)
		}
		if schedule.narrowBudget() != 135*time.Second {
			t.Fatalf("timeout did not expand the next budget: %s", schedule.narrowBudget())
		}
		if got := schedule.notBefore.Sub(now); got != storageCooldown(90*time.Second) {
			t.Fatalf("timeout cooldown = %s", got)
		}
		now = second.At.Add(resources.DiskCadence - time.Second)
		tick()
		if fullCalls != 1 || narrowCalls != 1 {
			t.Fatal("fallback ran before the next scheduled pass")
		}
		now = now.Add(time.Second)
		tick()
		second = takePoint()
		if fullCalls != 2 || narrowCalls != 1 || schedule.fullNext || schedule.notBefore.Sub(now) != storageCooldown(fullDuration) {
			t.Fatalf("fallback did not resume the regular schedule: full=%d narrow=%d schedule=%+v", fullCalls, narrowCalls, schedule)
		}
	} else if schedule.narrowBudget() != 105*time.Second {
		t.Fatalf("narrow duration did not update the budget: %s", schedule.narrowBudget())
	}
	if second.Failed || !second.At.After(first.At) || !second.At.Equal(now) || len(second.Sandboxes) != 2 ||
		second.Sandboxes[1].SandboxID != "new" || second.Sandboxes[1].Bytes == nil || *second.Sandboxes[1].Bytes != 4096 {
		t.Fatalf("automatic refresh did not publish the new sandbox: %+v", second)
	}
	if repository.requested != 1 || repository.completed != 1 {
		t.Fatalf("automatic refresh altered request counters: requested=%d completed=%d", repository.requested, repository.completed)
	}
}

func TestSandboxDiskBudgetIsBounded(t *testing.T) {
	if got := (&storageLoopSchedule{}).narrowBudget(); got != sandboxDiskBudgetMin {
		t.Fatalf("cold narrow budget = %s", got)
	}
	schedule := storageLoopSchedule{narrowTime: 10 * time.Minute}
	if got := schedule.narrowBudget(); got != storage.DefaultBudget {
		t.Fatalf("maximum narrow budget = %s", got)
	}
}
