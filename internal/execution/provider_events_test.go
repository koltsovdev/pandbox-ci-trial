package execution

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// providerAttemptRecord is a running Codex execution on its given attempt.
func providerAttemptRecord(id string, attempt int, status State) Record {
	r := checkpointJob(id, status)
	r.Agent = &AgentAnnotation{Kind: "codex"}
	r.Provider = initialProvider(r)
	r.RuntimeIncarnation = "incarnation"
	for i := 1; i <= attempt; i++ {
		r.Provider.Attempts = append(r.Provider.Attempts, ProviderAttempt{ID: providerAttemptID(r, i), Offset: uint64(i)})
		r.Provider.Attempts[i-1].LatestCursor = 1
	}
	r.Provider.Attempt = attempt
	r.Provider.ThreadID = "11111111-1111-4111-8111-111111111111"
	if attempt > 0 {
		r.Provider.Phase = "started"
	}
	return r
}

func TestProviderRetryCanceledOnlyForRetriedExecutions(t *testing.T) {
	for _, attempt := range []int{0, 1} {
		t.Run(map[int]string{0: "never_retried", 1: "running_retry"}[attempt], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := providerAttemptRecord("cancel-events", attempt, StateRunning)
				runtime := newAgentExecutionRuntime()
				runtime.set(providerProcess(r).ID, agentExecution{ID: providerProcess(r).ID, RuntimeIncarnation: "incarnation", Status: StateRunning, EarliestCursor: 1})
				service, _ := checkpointService(t, runtime, checkpointRecords(r), 1)
				events := &providerEventLog{}
				service.logger = slog.New(events)
				defer service.Shutdown(context.Background())
				if err := service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := service.Cancel(t.Context(), "owner", r.ID); err != nil {
					t.Fatal(err)
				}
				done := providerRecord(t, service, r.ID, StateCanceled)
				time.Sleep(time.Second)
				synctest.Wait()
				if got := events.count("provider_retry_canceled"); got != attempt {
					t.Fatalf("provider_retry_canceled emitted %d times for attempt %d", got, attempt)
				}
				if done.Provider.Phase != "canceled" {
					t.Fatal(done.Provider.Phase)
				}
			})
		})
	}
}

func TestProviderRuntimeLossHasItsOwnPhase(t *testing.T) {
	for _, status := range []State{StateRunning, StateRetryWaiting} {
		t.Run(string(status), func(t *testing.T) {
			r := providerAttemptRecord("lost-runtime", 0, status)
			r.RuntimeIncarnation = "previous"
			if status == StateRetryWaiting {
				next := time.Now().Add(time.Minute)
				r.Provider.NextAttemptAt = &next
				r.Provider.ReasonCode = "provider_capacity"
				r.Provider.Phase = "scheduled"
			}
			service, _ := checkpointService(t, newAgentExecutionRuntime(), checkpointRecords(r), 1)
			events := &providerEventLog{}
			service.logger = slog.New(events)
			if err := service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			lost, _ := service.Get(t.Context(), "owner", r.ID)
			if lost.Status != StateLost || lost.Provider.Phase != providerPhaseLost {
				t.Fatalf("runtime loss reported as status=%s phase=%s", lost.Status, lost.Provider.Phase)
			}
			retried := 0
			if status == StateRetryWaiting {
				retried = 1
			}
			if canceled, ended := events.count("provider_retry_canceled"), events.count(providerRetryEvent(providerPhaseLost)); canceled != 0 || ended != retried {
				t.Fatalf("runtime loss events: canceled=%d lost=%d, want 0 and %d", canceled, ended, retried)
			}
		})
	}
}
