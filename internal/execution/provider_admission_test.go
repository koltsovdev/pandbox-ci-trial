package execution

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type providerAdmissionBarrier struct {
	entered, released   chan struct{}
	enterOnce, exitOnce sync.Once
}

func newProviderAdmissionBarrier() *providerAdmissionBarrier {
	return &providerAdmissionBarrier{entered: make(chan struct{}), released: make(chan struct{})}
}

func (b *providerAdmissionBarrier) hold(ctx context.Context) error {
	b.enterOnce.Do(func() { close(b.entered) })
	select {
	case <-b.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *providerAdmissionBarrier) holdAppliedWrite(ctx context.Context, write func() (bool, error)) (bool, error) {
	applied, err := write()
	if err == nil && applied {
		err = b.hold(ctx)
	}
	return applied, err
}

func (b *providerAdmissionBarrier) check(t *testing.T, phase string) {
	t.Helper()
	select {
	case <-b.entered:
	default:
		t.Fatalf("did not reach %s", phase)
	}
}

func (b *providerAdmissionBarrier) release() {
	b.exitOnce.Do(func() { close(b.released) })
}

type providerAdmissionRepo struct {
	*executionRepo
	outcome       State
	writeOutcome  func(context.Context, func() (bool, error)) (bool, error)
	readRecord    func(context.Context, Record) (Record, error)
	retryDispatch *providerAdmissionBarrier
}

func (r *providerAdmissionRepo) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	write := func() (bool, error) { return r.executionRepo.UpdateExecution(ctx, id, from, to, fields) }
	if r.writeOutcome != nil && from == StateRunning && to == r.outcome {
		return r.writeOutcome(ctx, write)
	}
	if r.retryDispatch != nil && from == StateRetryWaiting && to == StateDispatching {
		if err := r.retryDispatch.hold(ctx); err != nil {
			return false, err
		}
	}
	return write()
}

func (r *providerAdmissionRepo) ExecutionByID(ctx context.Context, id string) (Record, error) {
	record, err := r.executionRepo.ExecutionByID(ctx, id)
	if err == nil && r.readRecord != nil {
		return r.readRecord(ctx, record)
	}
	return record, err
}

func keepNextProviderRunning(runtime *capacityRuntime) {
	runtime.fixtureMu.Lock()
	runtime.running = true
	runtime.fixtureMu.Unlock()
}

func TestCreateCountsProviderOutcomeWhileItsWriteAcknowledgmentIsHeld(t *testing.T) {
	for _, contenders := range []int{1, 2} {
		t.Run(fmt.Sprintf("contenders=%d", contenders), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				outcome := newProviderAdmissionBarrier()
				defer outcome.release()
				runtime := newCapacityRuntime(1)
				repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting, writeOutcome: outcome.holdAppliedWrite}
				service, _ := checkpointService(t, runtime, repo, 1)
				first, err := service.Create(t.Context(), capacityRequest("first"))
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				outcome.check(t, "durable outcome before acknowledgement")
				if stored, err := repo.executionRepo.ExecutionByID(t.Context(), first.ID); err != nil || stored.Status != StateRetryWaiting {
					t.Fatalf("outcome is not visible: %s, %v", stored.Status, err)
				}
				keepNextProviderRunning(runtime)
				results := make(chan error, contenders)
				for i := range contenders {
					go func() {
						_, err := service.Create(t.Context(), capacityRequest(fmt.Sprintf("next-%d", i)))
						results <- err
					}()
				}
				synctest.Wait()
				outcome.release()
				synctest.Wait()
				if len(results) != contenders {
					t.Fatalf("only %d of %d Create calls completed", len(results), contenders)
				}
				admitted := 0
				for range contenders {
					switch err := <-results; {
					case err == nil:
						admitted++
					case errors.Is(err, ErrCapacity):
					default:
						t.Fatalf("unexpected admission result: %v", err)
					}
				}
				if admitted != 1 {
					t.Fatalf("admitted %d of %d contenders for the released slot, want 1", admitted, contenders)
				}
			})
		})
	}
}

func TestCreateCountsConfirmedOutcomesAgainstBothFullLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outcome := newProviderAdmissionBarrier()
		defer outcome.release()
		runtime := newCapacityRuntime(2)
		repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting, writeOutcome: outcome.holdAppliedWrite}
		service, _ := checkpointService(t, runtime, repo, 2)
		first, err := service.Create(t.Context(), capacityRequest("first"))
		if err != nil {
			t.Fatal(err)
		}
		otherRequest := capacityRequest("other-first")
		otherRequest.SessionID = "other-session"
		other, err := service.Create(t.Context(), otherRequest)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for _, id := range []string{first.ID, other.ID} {
			if stored, err := repo.executionRepo.ExecutionByID(t.Context(), id); err != nil || stored.Status != StateRetryWaiting {
				t.Fatalf("outcome for %s is not visible: %s, %v", id, stored.Status, err)
			}
		}
		// This is the occupancy a Manager can reconstruct above its configured
		// limit when more executions had been running before its start.
		service.mu.Lock()
		service.maxConcurrent = 1
		service.mu.Unlock()
		keepNextProviderRunning(runtime)
		if _, err := service.Create(t.Context(), capacityRequest("next")); err != nil {
			t.Fatalf("confirmed outcomes should free both full limits: %v", err)
		}
	})
}

func TestCreateStopsReadingCompletionsOnceCapacityIsAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outcome := newProviderAdmissionBarrier()
		defer outcome.release()
		runtime := newCapacityRuntime(2)
		repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting, writeOutcome: outcome.holdAppliedWrite}
		var countReads atomic.Bool
		var reads atomic.Int32
		repo.readRecord = func(ctx context.Context, r Record) (Record, error) {
			if countReads.Load() && r.Status == StateRetryWaiting && reads.Add(1) > 1 {
				<-ctx.Done()
				return Record{}, ctx.Err()
			}
			return r, nil
		}
		service, _ := checkpointService(t, runtime, repo, 2)
		originals := make([]Record, 0, 2)
		for i := range 2 {
			r, err := service.Create(t.Context(), capacityRequest(fmt.Sprintf("finishing-%d", i)))
			if err != nil {
				t.Fatal(err)
			}
			originals = append(originals, r)
		}
		synctest.Wait()
		for _, r := range originals {
			if got, err := repo.executionRepo.ExecutionByID(t.Context(), r.ID); err != nil || got.Status != StateRetryWaiting {
				t.Fatalf("fixture outcome %s: %s, %v", r.ID, got.Status, err)
			}
		}
		keepNextProviderRunning(runtime)
		countReads.Store(true)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := service.Create(ctx, capacityRequest("next")); err != nil {
			t.Fatalf("Create with enough confirmed capacity failed after %d reads: %v", reads.Load(), err)
		}
		if got := reads.Load(); got != 1 {
			t.Fatalf("confirmed %d outcomes for one needed slot", got)
		}
	})
}

func TestProviderFinishKeepsTheReservationWhenTheOutcomeWasNotWritten(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprintf("ambiguous=%t", ambiguous), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newCapacityRuntime(1)
				repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting}
				var attempted atomic.Bool
				repo.writeOutcome = func(_ context.Context, _ func() (bool, error)) (bool, error) {
					attempted.Store(true)
					if ambiguous {
						return false, errors.New("outcome write response unavailable")
					}
					return false, nil
				}
				service, _ := checkpointService(t, runtime, repo, 1)
				first, err := service.Create(t.Context(), capacityRequest("first"))
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if stored, err := repo.ExecutionByID(t.Context(), first.ID); !attempted.Load() || err != nil || stored.Status != StateRunning {
					t.Fatalf("fixture did not leave an unwritten outcome: attempted=%v status=%s err=%v", attempted.Load(), stored.Status, err)
				}
				if _, err := service.Create(t.Context(), capacityRequest("next")); !errors.Is(err, ErrCapacity) {
					t.Fatalf("unconfirmed outcome admission error = %v, want %v", err, ErrCapacity)
				}
				assertProviderCapacity(t, service, first, 1)
			})
		})
	}
}

func assertProviderCapacity(t *testing.T, service *Service, r Record, want int) {
	t.Helper()
	service.mu.Lock()
	defer service.mu.Unlock()
	_, reserved := service.reservations[r.ID]
	if service.outstanding != want || service.outstandingBySession[r.SessionID] != want || reserved != (want != 0) {
		t.Fatalf("reservation present=%v global=%d session=%d, want both counters %d", reserved, service.outstanding, service.outstandingBySession[r.SessionID], want)
	}
}

type providerCleanupBarrierRuntime struct {
	*capacityRuntime
	cleanup *providerAdmissionBarrier
	armed   atomic.Bool
}

type providerCleanupBarrierBridge struct {
	appRuntime.AgentBridge
	runtime *providerCleanupBarrierRuntime
}

func (r *providerCleanupBarrierRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.capacityRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &providerCleanupBarrierBridge{bridge, r}, nil
}

func (b *providerCleanupBarrierBridge) Send(ctx context.Context, message any) error {
	if request, ok := message.(map[string]any); ok && request["type"] == "execution.list" && b.runtime.armed.CompareAndSwap(true, false) {
		if err := b.runtime.cleanup.hold(ctx); err != nil {
			return err
		}
	}
	return b.AgentBridge.Send(ctx, message)
}

func TestProviderFinishClearsConfirmedCapacityBeforeMonitorCleanup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        State
		lostAck       bool
		firstReadLost bool
	}{
		{"acknowledged-with-failed-readback", StateSucceeded, false, true},
		{"ambiguous-with-immediate-proof", StateRetryWaiting, true, false},
		{"ambiguous-with-monitor-proof", StateRetryWaiting, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failures := 0
				if tc.status == StateRetryWaiting {
					failures = 1
				}
				runtime := &providerCleanupBarrierRuntime{capacityRuntime: newCapacityRuntime(failures), cleanup: newProviderAdmissionBarrier()}
				defer runtime.cleanup.release()
				var failRead atomic.Bool
				repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: tc.status}
				repo.writeOutcome = func(_ context.Context, write func() (bool, error)) (bool, error) {
					applied, err := write()
					if err == nil && applied {
						failRead.Store(tc.firstReadLost)
						if tc.lostAck {
							return false, errors.New("outcome write acknowledgement lost")
						}
					}
					return applied, err
				}
				repo.readRecord = func(_ context.Context, r Record) (Record, error) {
					if r.Status == tc.status && failRead.CompareAndSwap(true, false) {
						return Record{}, errors.New("outcome read unavailable")
					}
					return r, nil
				}
				service, _ := checkpointService(t, runtime, repo, 1)
				first, err := service.Create(t.Context(), capacityRequest("first"))
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if stored, err := repo.executionRepo.ExecutionByID(t.Context(), first.ID); err != nil || stored.Status != tc.status {
					t.Fatalf("outcome was not committed: %s, %v", stored.Status, err)
				}
				want := 0
				if tc.lostAck && tc.firstReadLost {
					want = 1
				}
				assertProviderCapacity(t, service, first, want)

				runtime.armed.Store(true)
				time.Sleep(providerReconnectDelay)
				synctest.Wait()
				runtime.cleanup.check(t, "monitor cleanup after reading the outcome")
				if !service.hasLiveMonitor(first.ID) {
					t.Fatal("fixture let the old monitor exit")
				}
				assertProviderCapacity(t, service, first, 0)
				keepNextProviderRunning(runtime.capacityRuntime)
				if _, err := service.Create(t.Context(), capacityRequest("next")); err != nil {
					t.Fatalf("next Create while the old monitor was held: %v", err)
				}
			})
		})
	}
}

func TestCancelConfirmsAWaitingOutcomeBeforeReplacingIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := &providerCleanupBarrierRuntime{capacityRuntime: newCapacityRuntime(1), cleanup: newProviderAdmissionBarrier()}
		defer runtime.cleanup.release()
		repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting}
		var failRead atomic.Bool
		repo.writeOutcome = func(_ context.Context, write func() (bool, error)) (bool, error) {
			applied, err := write()
			if err == nil && applied {
				failRead.Store(true)
				return false, errors.New("outcome write acknowledgement lost")
			}
			return applied, err
		}
		repo.readRecord = func(_ context.Context, r Record) (Record, error) {
			if r.Status == StateRetryWaiting && failRead.CompareAndSwap(true, false) {
				return Record{}, errors.New("outcome read unavailable")
			}
			return r, nil
		}
		service, _ := checkpointService(t, runtime, repo, 1)
		first, err := service.Create(t.Context(), capacityRequest("first"))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		assertProviderCapacity(t, service, first, 1)
		if waiting, err := service.Get(t.Context(), "owner", first.ID); err != nil || waiting.Status != StateRetryWaiting {
			t.Fatalf("the committed wait is not visible: %s, %v", waiting.Status, err)
		}
		if err := service.Cancel(t.Context(), "owner", first.ID); err != nil {
			t.Fatal(err)
		}
		runtime.armed.Store(true)
		time.Sleep(providerReconnectDelay)
		synctest.Wait()
		runtime.cleanup.check(t, "old monitor cleanup after cancellation")
		if canceled, err := repo.ExecutionByID(t.Context(), first.ID); err != nil || canceled.Status != StateCanceled || canceled.ResourceState != "drained" || !service.hasLiveMonitor(first.ID) {
			t.Fatalf("want canceled wait with live monitor, got %s/%s, %v", canceled.Status, canceled.ResourceState, err)
		}
		keepNextProviderRunning(runtime.capacityRuntime)
		if _, err := service.Create(t.Context(), capacityRequest("next")); err != nil {
			t.Fatalf("Create after canceling the committed wait: %v", err)
		}
	})
}

func TestProviderSchedulerConfirmsAWaitBeforeExpiringIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ack, expiredReadback := newProviderAdmissionBarrier(), newProviderAdmissionBarrier()
		defer ack.release()
		defer expiredReadback.release()
		runtime := newCapacityRuntime(1)
		repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting}
		var failWaitRead, holdExpiredRead atomic.Bool
		repo.writeOutcome = func(ctx context.Context, write func() (bool, error)) (bool, error) {
			applied, err := ack.holdAppliedWrite(ctx, write)
			if err != nil || !applied {
				return applied, err
			}
			failWaitRead.Store(true)
			return false, errors.New("outcome write acknowledgement lost")
		}
		repo.readRecord = func(ctx context.Context, r Record) (Record, error) {
			if r.Status == StateRetryWaiting && failWaitRead.CompareAndSwap(true, false) {
				return Record{}, errors.New("outcome read unavailable")
			}
			if r.Status == StateFailed && r.Reason == string(providerReasonDeadlineExceeded) && holdExpiredRead.CompareAndSwap(true, false) {
				return r, expiredReadback.hold(ctx)
			}
			return r, nil
		}
		service, _ := checkpointService(t, runtime, repo, 1)
		var clockOffset atomic.Int64
		service.now = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
		request := capacityRequest("first")
		request.Timeout = 11 * time.Second
		first, err := service.Create(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		ack.check(t, "durable wait before acknowledgement")
		waiting, err := repo.executionRepo.ExecutionByID(t.Context(), first.ID)
		if err != nil || waiting.Status != StateRetryWaiting || waiting.DeadlineAt == nil {
			t.Fatalf("waiting outcome: %s, %v", waiting.Status, err)
		}
		// Reach the deadline without waking the monitor's reconnect timer.
		clockOffset.Store(int64(time.Until(*waiting.DeadlineAt)))
		ack.release()
		synctest.Wait()
		assertProviderCapacity(t, service, first, 1)

		holdExpiredRead.Store(true)
		reconciled := make(chan error, 1)
		go func() { reconciled <- service.ReconcileProviderWaits(t.Context()) }()
		synctest.Wait()
		expiredReadback.check(t, "scheduler's readback after committing expiry")
		expired, err := service.Get(t.Context(), "owner", first.ID)
		if err != nil || expired.Status != StateFailed || expired.Reason != string(providerReasonDeadlineExceeded) ||
			expired.ResourceState != "drained" || expired.Provider == nil || expired.Provider.Attempt != 0 || !service.hasLiveMonitor(first.ID) {
			t.Fatalf("want expired wait with the old monitor still live, got %s/%s, provider=%+v, %v", expired.Status, expired.ResourceState, expired.Provider, err)
		}
		keepNextProviderRunning(runtime)
		if _, err := service.Create(t.Context(), capacityRequest("next")); err != nil {
			t.Fatalf("Create while expiry readback was held: %v", err)
		}
		expiredReadback.release()
		if err := <-reconciled; err != nil {
			t.Fatal(err)
		}
	})
}

func TestOldProviderOutcomeDoesNotReleaseAReservedRetryBeforeItsIntent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outcome, staleRead, retryDispatch := newProviderAdmissionBarrier(), newProviderAdmissionBarrier(), newProviderAdmissionBarrier()
		defer outcome.release()
		defer staleRead.release()
		defer retryDispatch.release()
		runtime := newCapacityRuntime(1)
		repo := &providerAdmissionRepo{executionRepo: checkpointRecords(), outcome: StateRetryWaiting, writeOutcome: outcome.holdAppliedWrite, retryDispatch: retryDispatch}
		var capture atomic.Bool
		repo.readRecord = func(ctx context.Context, record Record) (Record, error) {
			if record.Status == StateRetryWaiting && capture.CompareAndSwap(true, false) {
				return record, staleRead.hold(ctx)
			}
			return record, nil
		}
		service, _ := checkpointService(t, runtime, repo, 1)
		var clockOffset atomic.Int64
		service.now = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		first, err := service.Create(t.Context(), capacityRequest("first"))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		outcome.check(t, "durable outcome before acknowledgement")
		waiting, err := repo.executionRepo.ExecutionByID(t.Context(), first.ID)
		if err != nil || waiting.Status != StateRetryWaiting || waiting.Provider.NextAttemptAt == nil {
			t.Fatalf("first attempt did not schedule a retry: %s, %v", waiting.Status, err)
		}

		capture.Store(true)
		created := make(chan error, 1)
		go func() {
			_, err := service.Create(t.Context(), capacityRequest("next"))
			created <- err
		}()
		synctest.Wait()
		staleRead.check(t, "admission read of the first attempt's outcome")
		outcome.release()
		synctest.Wait()
		time.Sleep(providerReconnectDelay)
		synctest.Wait()
		if service.hasLiveMonitor(first.ID) {
			t.Fatal("first monitor still owns the execution")
		}
		clockOffset.Store(int64(time.Until(*waiting.Provider.NextAttemptAt)))

		reconciled := make(chan error, 1)
		go func() { reconciled <- service.Reconcile(t.Context()) }()
		synctest.Wait()
		retryDispatch.check(t, "retry reservation before its dispatch intent")
		if current, err := repo.executionRepo.ExecutionByID(t.Context(), first.ID); err != nil || current.Status != StateRetryWaiting || current.Provider.Attempt != waiting.Provider.Attempt {
			t.Fatalf("retry intent was already visible: status=%s provider=%+v err=%v", current.Status, current.Provider, err)
		}
		assertProviderCapacity(t, service, first, 1)
		staleRead.release()
		synctest.Wait()
		select {
		case err := <-created:
			if !errors.Is(err, ErrCapacity) {
				t.Fatalf("earlier outcome discounted the retry reservation: %v", err)
			}
		default:
			t.Fatal("Create did not finish after the stale read returned")
		}
		assertProviderCapacity(t, service, first, 1)
		retryDispatch.release()
		if err := <-reconciled; err != nil {
			t.Fatal(err)
		}
	})
}

func TestProviderOutcomeAndMonitorExitWakeDifferentRecoveryWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := &providerCleanupBarrierRuntime{capacityRuntime: newCapacityRuntime(1), cleanup: newProviderAdmissionBarrier()}
		defer runtime.cleanup.release()
		repo := checkpointRecords()
		service, _ := checkpointService(t, runtime, repo, 2)
		var clockOffset atomic.Int64
		service.now = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		wake := make(chan struct{}, 1)
		var calls atomic.Int32
		service.SetRecoveryNotifier(func() {
			calls.Add(1)
			select {
			case wake <- struct{}{}:
			default:
			}
		})
		defer service.SetRecoveryNotifier(nil)
		passes := 0
		runPass := func(wantCalls int32) {
			t.Helper()
			select {
			case <-wake:
			default:
				t.Fatal("expected a global recovery wake")
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("recovery calls = %d, want %d", got, wantCalls)
			}
			if err := service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			passes++
		}

		if reserved, err := service.reserve("occupied-slot", "session", true); !reserved || err != nil {
			t.Fatalf("reserve the other slot: %v, %v", reserved, err)
		}
		first, err := service.Create(t.Context(), capacityRequest("first"))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		waiting, err := repo.ExecutionByID(t.Context(), first.ID)
		if err != nil || waiting.Status != StateRetryWaiting || waiting.Provider.NextAttemptAt == nil {
			t.Fatalf("waiting outcome: %s, %v", waiting.Status, err)
		}
		clockOffset.Store(int64(time.Until(*waiting.Provider.NextAttemptAt)))
		keepNextProviderRunning(runtime.capacityRuntime)
		neighbor := checkpointJob("queued-neighbor", StateQueued)
		if inserted, err := repo.InsertExecution(t.Context(), neighbor); !inserted || err != nil {
			t.Fatalf("insert the queued neighbor: %v, %v", inserted, err)
		}
		runPass(1)
		synctest.Wait()
		if got, err := repo.ExecutionByID(t.Context(), neighbor.ID); err != nil || got.Status != StateRunning {
			t.Fatalf("outcome wake did not start the queued neighbor: %s, %v", got.Status, err)
		}
		if got, err := repo.ExecutionByID(t.Context(), first.ID); err != nil || got.Status != StateRetryWaiting || !service.hasLiveMonitor(first.ID) {
			t.Fatalf("outcome wake should leave the due retry behind its live owner: %s, %v", got.Status, err)
		}

		service.releaseReservation("occupied-slot")
		runtime.armed.Store(true)
		time.Sleep(providerReconnectDelay)
		synctest.Wait()
		runtime.cleanup.check(t, "old monitor cleanup")
		if calls.Load() != 1 || len(wake) != 0 {
			t.Fatal("monitor requested recovery before relinquishing ownership")
		}
		runtime.cleanup.release()
		synctest.Wait()
		runPass(2)
		synctest.Wait()
		if got, err := repo.ExecutionByID(t.Context(), first.ID); err != nil || got.Status != StateRunning || got.Provider.Attempt != 1 {
			t.Fatalf("monitor exit wake did not start the due retry: %s, %v", got.Status, err)
		}
		if calls.Load() != 2 || passes != 2 || len(wake) != 0 {
			t.Fatalf("global recovery calls=%d passes=%d pending=%d, want 2, 2, 0", calls.Load(), passes, len(wake))
		}
	})
}
