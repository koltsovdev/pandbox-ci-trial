package execution

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// providerEventLog records the slog message of every provider log call.
type providerEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *providerEventLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *providerEventLog) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	l.events = append(l.events, record.Message)
	l.mu.Unlock()
	return nil
}
func (l *providerEventLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *providerEventLog) WithGroup(string) slog.Handler      { return l }
func (l *providerEventLog) count(event string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.events {
		if e == event {
			n++
		}
	}
	return n
}

func TestProviderDrainWaitDoesNotReplayTheJournal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		runtime.retained = true
		runtime.errorLine = "stream disconnected before completion"
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		events := &providerEventLog{}
		service.logger = slog.New(events)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("drain-wait"))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if subscribes := runtime.requested("execution.subscribe"); len(subscribes) != 1 {
			t.Fatalf("drain wait resubscribed %d times; after_cursor values %v", len(subscribes), afterCursors(subscribes))
		}
		// Backoff 1, 1, 2, 4, 8, then 10 seconds: six inspections in 30 seconds.
		if inspects := len(runtime.requested("execution.inspect")); inspects == 0 || inspects > 6 {
			t.Fatalf("drain wait inspected %d times in 30s, want a bounded backoff", inspects)
		}
		if observed, classified := events.count("provider_failure_observed"), events.count("provider_failure_classified"); observed != 2 || classified != 1 {
			t.Fatalf("diagnostic events repeated: observed=%d classified=%d", observed, classified)
		}
		current, _ := service.Get(t.Context(), "owner", original.ID)
		if current.Status != StateRunning || runtime.starts.Load() != 1 {
			t.Fatal("retained process passed the drain fence", current.Status, runtime.starts.Load())
		}
		runtime.mu.Lock()
		remote := runtime.executions[original.ID]
		remote.ResourceState = "drained"
		runtime.executions[original.ID] = remote
		runtime.mu.Unlock()
		time.Sleep(providerDrainPollMax)
		synctest.Wait()
		waiting, _ := service.Get(t.Context(), "owner", original.ID)
		if waiting.Status != StateRetryWaiting || waiting.Provider.Attempt != 0 {
			t.Fatal("drained capacity failure was not scheduled", waiting.Status, waiting.Provider)
		}
	})
}

func TestProviderMonitorResumesItsCursorAfterReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(0)
		runtime.running = true
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("reconnect"))
		if err != nil {
			t.Fatal(err)
		}
		providerRecord(t, service, original.ID, StateRunning)
		// The fixture sends no keepalives, so each live subscription expires.
		time.Sleep(2 * streamLivenessInterval)
		synctest.Wait()
		subscribes := runtime.requested("execution.subscribe")
		if len(subscribes) < 2 {
			t.Fatal("transport did not reconnect", len(subscribes))
		}
		for _, cursor := range afterCursors(subscribes)[1:] {
			if cursor != 1 {
				t.Fatalf("reconnect replayed the journal; after_cursor values %v", afterCursors(subscribes))
			}
		}
	})
}

func afterCursors(requests []map[string]any) []float64 {
	cursors := make([]float64, 0, len(requests))
	for _, request := range requests {
		cursor, _ := request["after_cursor"].(float64)
		cursors = append(cursors, cursor)
	}
	return cursors
}

// providerDiagnosticSaveFailure fails the first save that would classify a
// capacity diagnostic, without applying it.
type providerDiagnosticSaveFailure struct {
	Repository
	failed atomic.Bool
}

func (r *providerDiagnosticSaveFailure) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if p, ok := fields["provider"].(*ProviderState); ok && p.ReasonCode == "provider_capacity" && r.failed.CompareAndSwap(false, true) {
		return false, errors.New("diagnostic save unavailable")
	}
	return r.Repository.UpdateExecution(ctx, id, from, to, fields)
}

func TestProviderFinalLineSurvivesAFailedDiagnosticSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		runtime.errorLine = "stream disconnected before completion"
		runtime.unterminated = true
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		repository := &providerDiagnosticSaveFailure{Repository: service.repository}
		service.repository = repository
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("final-line"))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if !repository.failed.Load() {
			t.Fatal("fixture never failed the capacity diagnostic save")
		}
		current, _ := service.Get(t.Context(), "owner", original.ID)
		retried := current.Provider != nil && (current.Status == StateRetryWaiting || current.Provider.Attempt > 0)
		if !retried || current.Status == StateFailed {
			t.Fatalf("final capacity line was lost: status=%s reason=%s provider=%+v", current.Status, current.Reason, current.Provider)
		}
	})
}
