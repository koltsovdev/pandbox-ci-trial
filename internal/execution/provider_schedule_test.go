package execution

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A due wait behind a busy admission gate must back off instead of making the
// manager reconcile every second, and must start as soon as capacity returns.
func TestProviderBlockedWaitBacksOffAndWakesOnAdmissionRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("blocked-wait"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		// The status becomes visible before the completed attempt frees its slot.
		service.mu.Lock()
		monitor := service.active[original.ID]
		service.mu.Unlock()
		if monitor != nil {
			<-monitor.done
		}
		assertProviderCapacity(t, service, original, 0)
		runtime.running = true
		neighbor, err := service.Create(t.Context(), capacityRequest("neighbor"))
		if err != nil {
			t.Fatal(err)
		}
		providerRecord(t, service, neighbor.ID, StateRunning)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		var wakes []time.Duration
		for range 4 {
			if err = service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			wakes = append(wakes, service.NextProviderWake(t.Context()))
		}
		if wakes[len(wakes)-1] < 8*time.Second {
			t.Fatalf("a due wait blocked by admission is polled every %v", wakes)
		}
		if still, _ := service.Get(t.Context(), "owner", original.ID); still.Status != StateRetryWaiting || runtime.starts.Load() != 2 {
			t.Fatal("blocked wait started without capacity", still.Status, runtime.starts.Load())
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go service.RunProviderScheduler(ctx)
		runtime.running = false
		if err = service.Cancel(t.Context(), "owner", neighbor.ID); err != nil {
			t.Fatal(err)
		}
		providerRecord(t, service, neighbor.ID, StateCanceled)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		done, _ := service.Get(t.Context(), "owner", original.ID)
		if done.Status != StateSucceeded || done.Provider.Attempt != 1 {
			t.Fatal("released admission did not wake the wait", done.Status, done.Provider)
		}
	})
}

// A scheduler that is already sleeping until its idle wake must learn about a
// wait persisted after it computed that wake.
func TestProviderSchedulerStartsANewlyScheduledWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go service.RunProviderScheduler(ctx)
		synctest.Wait()
		original, err := service.Create(t.Context(), capacityRequest("new-wait"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt) + providerMinimumWake)
		synctest.Wait()
		done, _ := service.Get(t.Context(), "owner", original.ID)
		if done.Status != StateSucceeded || done.Provider.Attempt != 1 {
			t.Fatal("scheduler missed a newly persisted wait", done.Status, done.Provider)
		}
	})
}

// The provider scheduler must not close admission for a global inventory: a
// neighbor's owner lock held across runtime I/O cannot reject a new Create.
func TestProviderSchedulerKeepsAdmissionOpen(t *testing.T) {
	due := time.Now().Add(-time.Second)
	waiting := providerAttemptRecord("due-wait", 0, StateRetryWaiting)
	waiting.Provider.NextAttemptAt, waiting.Provider.ReasonCode, waiting.Provider.Phase = &due, "provider_capacity", "scheduled"
	waiting.LatestCursor = 1
	neighbor := providerAttemptRecord("locked-neighbor", 0, StateRunning)
	runtime := newAgentExecutionRuntime()
	exit := 1
	runtime.set(waiting.ID, agentExecution{ID: waiting.ID, RuntimeIncarnation: "incarnation", Status: StateFailed, ExitCode: &exit, ResourceState: "drained", EarliestCursor: 1, LatestCursor: 1})
	runtime.set(neighbor.ID, agentExecution{ID: neighbor.ID, RuntimeIncarnation: "incarnation", Status: StateRunning, EarliestCursor: 1})
	service, _ := checkpointService(t, runtime, checkpointRecords(waiting, neighbor), 3)
	release := service.lockProvider(neighbor.ID)
	defer release()
	scheduled := make(chan error, 1)
	go func() { scheduled <- service.ReconcileProviderWaits(t.Context()) }()
	// Wait until the pass either finished or closed admission for an inventory.
	var passErr error
	for settled := false; !settled; {
		select {
		case passErr = <-scheduled:
			settled = true
		case <-time.After(time.Millisecond):
			service.mu.Lock()
			settled = service.recovering
			service.mu.Unlock()
		}
	}
	if _, err := service.Create(t.Context(), capacityRequest("new-work")); err != nil {
		t.Fatal("provider scheduling rejected a new execution:", err)
	}
	if passErr != nil {
		t.Fatal(passErr)
	}
	if retried, _ := service.Get(t.Context(), "owner", waiting.ID); retried.Provider.Attempt != 1 {
		t.Fatal("due wait was not started", retried.Status, retried.Provider)
	}
}
