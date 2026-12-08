package tools

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/storage"
)

type storageTestRepository struct {
	workerRepositoryStub
	mu        sync.Mutex
	requested int64
	completed int64
	snapshots []int64
	polls     int
	failures  []int64
}

func (r *storageTestRepository) StorageRequests(context.Context) (storage.State, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.polls++
	return storage.State{Requested: r.requested, Completed: r.completed}, nil
}
func (r *storageTestRepository) RequestStorageMeasurement(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested++
	return nil
}
func (r *storageTestRepository) RecordStorageSnapshot(_ context.Context, s storage.Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshots = append(r.snapshots, s.Revision)
	r.completed = max(r.completed, s.Revision)
	return nil
}
func (r *storageTestRepository) RecordStorageFailure(_ context.Context, revision int64, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, revision)
	r.completed = max(r.completed, revision)
	return nil
}

type storageTestCollector struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	err     error
}

func (c *storageTestCollector) Collect(context.Context) (storage.Snapshot, error) {
	c.calls.Add(1)
	c.started <- struct{}{}
	<-c.release
	return storage.Snapshot{}, c.err
}

// TestStorageRequestsMergeAndWaitForTheCooldown starts the worker with three
// pending events. One measurement answers them; events during it stay
// pending; nothing runs again before the cooldown, even after a failure.
func TestStorageRequestsMergeAndWaitForTheCooldown(t *testing.T) {
	for _, failing := range []bool{false, true} {
		repository := &storageTestRepository{requested: 2}
		collector := &storageTestCollector{started: make(chan struct{}, 1), release: make(chan struct{})}
		if failing {
			collector.err = storage.ErrEngineUnavailable
		}
		worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &builderStub{}, WorkerConfig{PollEvery: 5 * time.Millisecond, Storage: collector})
		if err != nil {
			t.Fatal(err)
		}
		var clock, reads atomic.Int64
		start := time.Now()
		worker.now = func() time.Time { reads.Add(1); return start.Add(time.Duration(clock.Load())) }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); worker.runStorageLoop(ctx) }()
		select {
		case <-collector.started:
		case <-time.After(5 * time.Second):
			t.Fatal("no measurement started")
		}
		// Two more events while the measurement runs.
		_ = repository.RequestStorageMeasurement(ctx)
		_ = repository.RequestStorageMeasurement(ctx)
		close(collector.release)
		var answered []int64
		for deadline := time.Now().Add(5 * time.Second); len(answered) == 0 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			repository.mu.Lock()
			answered = append(append([]int64(nil), repository.snapshots...), repository.failures...)
			repository.mu.Unlock()
		}
		// Several polls pass inside the cooldown without a second run.
		for polled := reads.Load(); reads.Load() < polled+5; time.Sleep(time.Millisecond) {
		}
		// The start request and the two pending ones were answered at once.
		if collector.calls.Load() != 1 || len(answered) != 1 || answered[0] != 3 {
			t.Fatalf("failing=%v calls=%d answered=%v", failing, collector.calls.Load(), answered)
		}
		clock.Store(int64(storageCooldownMin + time.Second))
		select {
		case <-collector.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the pending events were not measured after the cooldown")
		}
		cancel()
		<-done
		if collector.calls.Load() != 2 {
			t.Fatalf("calls %d", collector.calls.Load())
		}
	}
	if storageCooldown(time.Minute) != 5*time.Minute || storageCooldown(time.Second) != storageCooldownMin {
		t.Fatal("cooldown")
	}
}
