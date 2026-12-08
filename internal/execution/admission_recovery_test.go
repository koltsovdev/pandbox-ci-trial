package execution

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// heldInventoryRepository holds the next inventory of incomplete executions
// once hold was called: the pass that takes it stays inside its inventory
// until the test releases it. Later inventories pass.
type heldInventoryRepository struct {
	*executionRepo
	barrier sync.Mutex
	entered chan struct{}
	release chan struct{}
}

// hold arms the barrier for the next inventory. entered is closed when a
// pass has reached it; release lets that pass go on.
func (r *heldInventoryRepository) hold() (entered <-chan struct{}, release func()) {
	r.barrier.Lock()
	defer r.barrier.Unlock()
	r.entered, r.release = make(chan struct{}), make(chan struct{})
	gate := r.release
	return r.entered, sync.OnceFunc(func() { close(gate) })
}

func (r *heldInventoryRepository) ListIncompleteExecutions(ctx context.Context) ([]Record, error) {
	r.barrier.Lock()
	entered, release := r.entered, r.release
	r.entered, r.release = nil, nil
	r.barrier.Unlock()
	if entered != nil {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	return r.executionRepo.ListIncompleteExecutions(ctx)
}

// startedService is a service whose first inventory, the one of a Manager
// start, has completed.
func startedService(t *testing.T, runtime *capacityRuntime, capacity int) (*Service, *heldInventoryRepository) {
	t.Helper()
	repository := &heldInventoryRepository{executionRepo: checkpointRecords()}
	service, _ := checkpointService(t, runtime, repository, capacity)
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	return service, repository
}

// A provider execution that ends normally asks for a global reconciliation
// twice, at its outcome and at its monitor's exit. The inventory of that
// pass must not refuse the next request while the slot is free.
func TestNormalOutcomeKeepsAdmissionOpenDuringItsInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, repository := startedService(t, newCapacityRuntime(0), 1)
		defer service.Shutdown(context.Background())
		// The recovery loop of the Manager: one pass per coalesced request.
		requests := make(chan struct{}, 1)
		passes := make(chan error, 8)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-requests:
					passes <- service.Reconcile(ctx)
				}
			}
		}()
		service.SetRecoveryNotifier(func() {
			select {
			case requests <- struct{}{}:
			default:
			}
		})
		defer service.SetRecoveryNotifier(nil)
		entered, release := repository.hold()
		defer release()

		first, err := service.Create(t.Context(), capacityRequest("first"))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("the normal outcome did not start a reconciliation")
		}
		// The monitor reads the stored outcome on its next round and exits.
		time.Sleep(providerReconnectDelay)
		synctest.Wait()
		service.mu.Lock()
		monitoring, outstanding := service.liveMonitorLocked(first.ID), service.outstanding
		service.mu.Unlock()
		if ended, _ := service.Get(t.Context(), "owner", first.ID); ended.Status != StateSucceeded || monitoring || outstanding != 0 {
			t.Fatalf("first = %s, monitor live %v, outstanding %d", ended.Status, monitoring, outstanding)
		}

		next, err := service.Create(t.Context(), capacityRequest("next"))
		if err != nil {
			t.Fatalf("the next request was refused while the slot is free: %v", err)
		}
		release()
		synctest.Wait()
		if done, _ := service.Get(t.Context(), "owner", next.ID); done.Status != StateSucceeded {
			t.Fatalf("next = %s", done.Status)
		}
		for len(passes) > 0 {
			if err := <-passes; err != nil {
				t.Fatal(err)
			}
		}
	})
}

// A pass after start that no outcome asked for (the periodic one) does not
// refuse a request either.
func TestLateReconcileKeepsAdmissionOpenDuringItsInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, repository := startedService(t, newCapacityRuntime(0), 1)
		defer service.Shutdown(context.Background())
		entered, release := repository.hold()
		defer release()
		pass := make(chan error, 1)
		go func() { pass <- service.Reconcile(t.Context()) }()
		<-entered
		if _, err := service.Create(t.Context(), capacityRequest("during-a-late-pass")); err != nil {
			t.Fatalf("a late pass refused a request that fits: %v", err)
		}
		release()
		if err := <-pass; err != nil {
			t.Fatal(err)
		}
	})
}

// A due retry that waits for admission starts as soon as a normal outcome
// frees the slot, also while a pass is inside its inventory.
func TestAdmissionHeldWaitStartsDuringALateInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		service, repository := startedService(t, runtime, 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("held-wait"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		runtime.running = true
		neighbor, err := service.Create(t.Context(), capacityRequest("neighbor"))
		if err != nil {
			t.Fatal(err)
		}
		providerRecord(t, service, neighbor.ID, StateRunning)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go service.RunProviderScheduler(ctx)
		time.Sleep(providerMinimumWake)
		synctest.Wait()
		service.mu.Lock()
		hold, held := service.providerHolds[original.ID]
		service.mu.Unlock()
		if !held || hold.reason != providerHeldByAdmission {
			t.Fatalf("the due wait is not held by admission: %+v %v", hold, held)
		}

		entered, release := repository.hold()
		defer release()
		pass := make(chan error, 1)
		go func() { pass <- service.Reconcile(t.Context()) }()
		<-entered
		// The neighbor ends normally: its process exits with success and its
		// monitor reads that on its next connection.
		runtime.running = false
		code := 0
		runtime.set(neighbor.ID, agentExecution{ID: neighbor.ID, RuntimeIncarnation: "incarnation", Status: StateSucceeded, ExitCode: &code, EarliestCursor: 1, LatestCursor: 1, ResourceState: "drained"})
		time.Sleep(2 * streamLivenessInterval)
		synctest.Wait()
		if ended, _ := service.Get(t.Context(), "owner", neighbor.ID); ended.Status != StateSucceeded {
			t.Fatalf("neighbor = %s", ended.Status)
		}
		select {
		case err := <-pass:
			t.Fatalf("the inventory was not held: %v", err)
		default:
		}
		if retried, _ := service.Get(t.Context(), "owner", original.ID); retried.Provider.Attempt != 1 || retried.Status != StateSucceeded {
			t.Fatalf("the held wait did not start during the inventory: %s %+v", retried.Status, retried.Provider)
		}
		release()
		if err := <-pass; err != nil {
			t.Fatal(err)
		}
	})
}

// The first pass of a process is the recovery after a Manager start: until
// its inventory has restored the reservations of the work already
// dispatched, a new request is refused.
func TestStartupReconcileClosesAdmissionUntilItsInventoryEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		running := providerAttemptRecord("dispatched-before-restart", 0, StateRunning)
		runtime := newCapacityRuntime(0)
		runtime.running = true
		runtime.set(running.ID, agentExecution{ID: running.ID, RuntimeIncarnation: "incarnation", Status: StateRunning, EarliestCursor: 1})
		repository := &heldInventoryRepository{executionRepo: checkpointRecords(running)}
		service, _ := checkpointService(t, runtime, repository, 2)
		defer service.Shutdown(context.Background())
		entered, release := repository.hold()
		defer release()
		pass := make(chan error, 1)
		go func() { pass <- service.Reconcile(t.Context()) }()
		<-entered
		if _, err := service.Create(t.Context(), capacityRequest("before-the-inventory")); !errors.Is(err, ErrCapacity) || runtime.starts.Load() != 0 {
			t.Fatalf("a request was admitted before the first inventory ended: %v, starts %d", err, runtime.starts.Load())
		}
		release()
		if err := <-pass; err != nil {
			t.Fatal(err)
		}
		service.mu.Lock()
		_, restored := service.reservations[running.ID]
		outstanding := service.outstanding
		service.mu.Unlock()
		if !restored || outstanding != 1 {
			t.Fatalf("the dispatched execution has no reservation after the inventory: %v, outstanding %d", restored, outstanding)
		}
		if _, err := service.Create(t.Context(), capacityRequest("after-the-inventory")); err != nil {
			t.Fatalf("the free slot is refused after the inventory: %v", err)
		}
		if _, err := service.Create(t.Context(), capacityRequest("over-the-limit")); !errors.Is(err, ErrCapacity) {
			t.Fatalf("the restored reservation does not count: %v", err)
		}
	})
}
