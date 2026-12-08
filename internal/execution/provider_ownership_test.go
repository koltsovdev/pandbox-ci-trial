package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func providerRecoveredDispatch(t *testing.T) (*Service, Record) {
	t.Helper()
	runtime := newCapacityRuntime(0)
	r := checkpointJob("logical", StateDispatching)
	r.RuntimeIncarnation = "incarnation"
	r.Agent = capacityRequest("restore").Agent
	r.Argv = capacityRequest("restore").Argv
	r.SpecFingerprint = strings.Repeat("b", 64)
	r.Provider = initialProvider(r)
	r.Provider.Attempt = 1
	r.Provider.ThreadID = "11111111-1111-4111-8111-111111111111"
	r.Provider.Attempts = append(r.Provider.Attempts, ProviderAttempt{ID: "resumed", Offset: 1})
	r.Provider.Attempts[0].LatestCursor = 1
	runtime.set("resumed", agentExecution{ID: "resumed", Status: StateRunning, RuntimeIncarnation: "incarnation", ResourceState: "active"})
	service, _ := checkpointService(t, runtime, checkpointRecords(r), 1)
	done := make(chan struct{})
	close(done)
	service.active[r.ID] = &activeExecution{done: done, cancel: func() {}, completedAt: time.Now().UTC(), foregroundComplete: true}
	service.completed = []string{r.ID}
	return service, r
}
func TestProviderRestoresReservationAfterRetryDispatchPersistenceUncertainty(t *testing.T) {
	service, r := providerRecoveredDispatch(t)
	defer service.Shutdown(context.Background())
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	outstanding := service.outstanding
	reserved := service.reservations[r.ID]
	service.mu.Unlock()
	if outstanding != 1 || reserved != r.SessionID {
		t.Fatal("durable retry lost its reservation behind a completed-attempt fence", outstanding, reserved)
	}
	if acquired, err := service.reserve("neighbor", r.SessionID, true); err != ErrCapacity || acquired {
		t.Fatal("recovered process did not occupy admission", acquired, err)
	}
}
func TestProviderReplacementRemovesOldCompletedRetentionEntries(t *testing.T) {
	service, r := providerRecoveredDispatch(t)
	defer service.Shutdown(context.Background())
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	for _, id := range service.completed {
		if id == r.ID {
			service.mu.Unlock()
			t.Fatal("old completed attempt still indexes the replacement monitor")
		}
	}
	service.maxRetained = 1
	done := make(chan struct{})
	close(done)
	service.active["other"] = &activeExecution{done: done, cancel: func() {}, completedAt: time.Now().UTC()}
	service.completed = append(service.completed, "other")
	service.pruneCompletedLocked(service.currentTime())
	live := service.liveMonitorLocked(r.ID)
	service.mu.Unlock()
	if !live {
		t.Fatal("completed retention evicted a live replacement monitor")
	}
}

type providerProjectionReadbackFailure struct {
	Repository
	armed, failNext atomic.Bool
}

func (r *providerProjectionReadbackFailure) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	ok, err := r.Repository.UpdateExecution(ctx, id, from, to, fields)
	if ok && err == nil && to == StateRunning && r.armed.CompareAndSwap(true, false) {
		r.failNext.Store(true)
	}
	return ok, err
}
func (r *providerProjectionReadbackFailure) ExecutionByID(ctx context.Context, id string) (Record, error) {
	if r.failNext.CompareAndSwap(true, false) {
		return Record{}, errors.New("projection readback unavailable")
	}
	return r.Repository.ExecutionByID(ctx, id)
}
func TestProviderProjectionReadbackFailureRetainsLogicalMonitorIdentity(t *testing.T) {
	service, r := providerRecoveredDispatch(t)
	defer service.Shutdown(context.Background())
	repo := &providerProjectionReadbackFailure{Repository: service.repository}
	repo.armed.Store(true)
	service.repository = repo
	if err := service.Reconcile(t.Context()); err == nil {
		t.Fatal("fixture did not lose projection readback")
	}
	service.mu.Lock()
	_, empty := service.active[""]
	real := service.liveMonitorLocked(r.ID)
	service.mu.Unlock()
	if empty || !real {
		t.Fatal("uncertain projection installed a monitor without the durable execution identity", empty, real)
	}
}

type providerDispatchWriteFailure struct {
	readGate  chan struct{}
	blockRead atomic.Bool
	Repository
	armed, failRead atomic.Bool
	commit          bool
}

func (r *providerDispatchWriteFailure) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if from == StateRetryWaiting && to == StateDispatching && r.armed.CompareAndSwap(true, false) {
		r.blockRead.Store(true)
		if !r.commit {
			return false, errors.New("dispatch write outcome unavailable")
		}
		ok, err := r.Repository.UpdateExecution(ctx, id, from, to, fields)
		r.failRead.Store(true)
		return ok, err
	}
	return r.Repository.UpdateExecution(ctx, id, from, to, fields)
}
func (r *providerDispatchWriteFailure) ExecutionByID(ctx context.Context, id string) (Record, error) {
	if r.failRead.CompareAndSwap(true, false) {
		return Record{}, errors.New("dispatch projection readback unavailable")
	}
	if r.readGate != nil && r.blockRead.Load() {
		select {
		case <-r.readGate:
		case <-ctx.Done():
			return Record{}, ctx.Err()
		}
	}
	return r.Repository.ExecutionByID(ctx, id)
}
func TestProviderUncertainRetryIntentKeepsAdmissionUntilReconciled(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprint("committed=", committed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newCapacityRuntime(1)
				repo := &providerDispatchWriteFailure{Repository: checkpointRecords(), commit: committed, readGate: make(chan struct{})}
				service, _ := checkpointService(t, runtime, repo, 1)
				defer service.Shutdown(context.Background())
				original, err := service.Create(t.Context(), capacityRequest("uncertain-write"))
				if err != nil {
					t.Fatal(err)
				}
				waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
				time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
				repo.armed.Store(true)
				if err = service.Reconcile(t.Context()); err == nil {
					t.Fatal("fixture did not lose retry persistence confirmation")
				}
				service.mu.Lock()
				held := service.reservations[original.ID]
				service.mu.Unlock()
				if held == "" {
					t.Fatal("uncertain dispatch intent released admission")
				}
				close(repo.readGate)
				synctest.Wait()
				if err = service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				done := providerRecord(t, service, original.ID, StateSucceeded)
				if done.Provider.Attempt != 1 || runtime.starts.Load() != 2 {
					t.Fatal("uncertain persistence spent or blocked provider budget", done.Provider, runtime.starts.Load())
				}
			})
		})
	}
}

type providerInitialDispatchFailure struct {
	Repository
	armed atomic.Bool
}

func (r *providerInitialDispatchFailure) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if from == StateQueued && to == StateDispatching && r.armed.CompareAndSwap(true, false) {
		return false, errors.New("initial dispatch persistence unavailable")
	}
	return r.Repository.UpdateExecution(ctx, id, from, to, fields)
}
func TestProviderInitialQueuedPersistenceFailureRemainsRecoverable(t *testing.T) {
	runtime := newCapacityRuntime(0)
	repo := &providerInitialDispatchFailure{Repository: checkpointRecords()}
	repo.armed.Store(true)
	service, _ := checkpointService(t, runtime, repo, 1)
	defer service.Shutdown(context.Background())
	accepted, err := service.Create(t.Context(), capacityRequest("queued-persistence"))
	if err != nil {
		t.Fatal(err)
	}
	done := providerRecord(t, service, accepted.ID, StateSucceeded)
	if done.Provider.Attempt != 0 || runtime.starts.Load() != 1 {
		t.Fatal("initial transport recovery spent provider budget", done.Provider, runtime.starts.Load())
	}
}
