package execution

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/session"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestProviderRetryRecoversSameExecutionAcrossRestartAndLostACK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		repository := checkpointRecords()
		service, _ := checkpointService(t, runtime, repository, 1)
		original, err := service.Create(t.Context(), capacityRequest("recover"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		if waiting.Provider.Attempt != 0 || waiting.Provider.NextAttemptAt.Sub(*waiting.AcceptedAt) < 10*time.Second {
			t.Fatal(waiting.Provider)
		}
		other, otherErr := service.Create(t.Context(), capacityRequest("another-session-work"))
		if otherErr != nil {
			t.Fatal("wait pinned execution slot", otherErr)
		}
		providerRecord(t, service, other.ID, StateSucceeded)
		if err = service.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		recovered, _ := checkpointService(t, runtime, repository, 1)
		defer recovered.Shutdown(context.Background())
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		runtime.loseStartAck.Store(true)
		_ = recovered.Reconcile(t.Context())
		done := providerRecord(t, recovered, original.ID, StateSucceeded)
		if done.Provider.Attempt != 1 || done.Provider.Phase != "recovered" || done.ID != original.ID {
			t.Fatal(done.Provider)
		}
		runtime.fixtureMu.Lock()
		defer runtime.fixtureMu.Unlock()
		if len(runtime.launches) != 3 {
			t.Fatal("ACK redelivery launched twice", len(runtime.launches))
		}
		assertResumeLaunch(t, runtime.launches[0], runtime.launches[2])
	})
}
func TestProviderRetryExactWaitsAndExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(10)
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("exhaust"))
		if err != nil {
			t.Fatal(err)
		}
		for attempt, delay := range capacityDelays {
			waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
			if waiting.Provider.Attempt != attempt || waiting.Provider.NextAttemptAt.Sub(service.now()) > delay {
				t.Fatal(waiting.Provider)
			}
			next := *waiting.Provider.NextAttemptAt
			for range 3 {
				if err = service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			replay := providerRecord(t, service, original.ID, StateRetryWaiting)
			if !replay.Provider.NextAttemptAt.Equal(next) {
				t.Fatal("replay reset durable wait")
			}
			time.Sleep(time.Until(next))
			if err = service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		done := providerRecord(t, service, original.ID, StateFailed)
		if runtime.starts.Load() != 5 || done.Provider.Attempt != 4 || done.Reason != "provider_capacity" || done.Provider.Phase != "exhausted" {
			t.Fatal(runtime.starts.Load(), done.Provider, done.Reason)
		}
		if err = service.Reconcile(t.Context()); err != nil || runtime.starts.Load() != 5 {
			t.Fatal("completed work was replayed", err)
		}
	})
}
func TestProviderUnknownThreadAndDrainFence(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{true: "missing_thread", false: "retained_process"}[missing], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newCapacityRuntime(2)
				runtime.noThread = missing
				runtime.retained = !missing
				service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
				defer service.Shutdown(context.Background())
				original, err := service.Create(t.Context(), capacityRequest("fence"))
				if err != nil {
					t.Fatal(err)
				}
				if missing {
					done := providerRecord(t, service, original.ID, StateFailed)
					if done.Reason != "recovery_required" {
						t.Fatal(done.Reason)
					}
				} else {
					time.Sleep(20 * time.Second)
					if err = service.Reconcile(t.Context()); err != nil {
						t.Fatal(err)
					}
					current, _ := service.Get(t.Context(), "owner", original.ID)
					if current.Status == StateRetryWaiting || current.Status.Terminal() {
						t.Fatal("retained process passed drain fence", current.Status)
					}
				}
				if runtime.starts.Load() != 1 {
					t.Fatal("unexpected replacement process")
				}
			})
		})
	}
}
func TestProviderCancellationAtDueTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(5)
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("cancel"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = service.Cancel(t.Context(), "owner", original.ID) }()
		go func() { defer wg.Done(); _ = service.Reconcile(t.Context()) }()
		wg.Wait()
		done := providerRecord(t, service, original.ID, StateCanceled)
		if done.Provider.NextAttemptAt != nil || runtime.starts.Load() > 2 {
			t.Fatal(done.Provider, runtime.starts.Load())
		}
		time.Sleep(20 * time.Minute)
		if err = service.Reconcile(t.Context()); err != nil || runtime.starts.Load() > 2 {
			t.Fatal(err)
		}
	})
}

func TestProviderCapacityDoesNotCarryIntoAnotherFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(5)
		runtime.messages = []string{capacityMessage, "authentication failed"}
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("different-error"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		if err = service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		done := providerRecord(t, service, original.ID, StateFailed)
		if runtime.starts.Load() != 2 || done.Provider.ReasonCode != "" || done.Provider.DiagnosticMessage != "authentication failed" || done.Provider.NextAttemptAt != nil {
			t.Fatal(done.Provider, runtime.starts.Load())
		}
	})
}
func TestProviderWaitingDeadlineAndSessionClose(t *testing.T) {
	for _, closeSession := range []bool{false, true} {
		t.Run(map[bool]string{true: "session_close", false: "deadline"}[closeSession], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newCapacityRuntime(5)
				service, sessions := checkpointService(t, runtime, checkpointRecords(), 1)
				defer service.Shutdown(context.Background())
				request := capacityRequest("stop-waiting")
				request.Timeout = time.Minute
				original, err := service.Create(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				providerRecord(t, service, original.ID, StateRetryWaiting)
				time.Sleep(2 * time.Minute)
				if closeSession {
					sessions.mu.Lock()
					sessions.record.Status = session.StateDeleted
					sessions.mu.Unlock()
				}
				if err = service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				want := StateFailed
				if closeSession {
					want = StateCanceled
				}
				done := providerRecord(t, service, original.ID, want)
				if runtime.starts.Load() != 1 || done.Provider.NextAttemptAt != nil {
					t.Fatal("wait was relaunched", done.Provider)
				}
			})
		})
	}
}

func TestProviderOrdinaryRootCompletionPreservesResourceOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(0)
		runtime.retained = true
		service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("retained-success"))
		if err != nil {
			t.Fatal(err)
		}
		done := providerRecord(t, service, original.ID, StateSucceeded)
		if done.ResourceState != "retained" {
			t.Fatal(done.ResourceState)
		}
		runtime.mu.Lock()
		remote := runtime.executions[original.ID]
		remote.ResourceState = "drained"
		runtime.executions[original.ID] = remote
		runtime.mu.Unlock()
		drained, err := service.Get(t.Context(), "owner", original.ID)
		if err != nil || drained.ResourceState != "drained" || drained.Status != StateSucceeded {
			t.Fatal(drained.ResourceState, err)
		}
	})
}

func TestProviderQueuedRecoveryRespectsReconstructedCapacity(t *testing.T) {
	runtime := newCapacityRuntime(1)
	runtime.holdStarts.Store(true)
	queued := checkpointJob("queued-codex", StateQueued)
	queued.Agent = &AgentAnnotation{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}
	queued.Provider = initialProvider(queued)
	running := checkpointJob("running", StateRunning)
	running.RuntimeIncarnation = "incarnation"
	runtime.set(running.ID, agentExecution{ID: running.ID, RuntimeIncarnation: "incarnation", Status: StateRunning})
	repo := &orderedExecutionRepo{executionRepo: checkpointRecords(queued, running), order: []string{queued.ID, running.ID}}
	service, _ := checkpointService(t, runtime, repo, 1)
	defer service.Shutdown(context.Background())
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, _ := repo.ExecutionByID(t.Context(), queued.ID)
	if current.Status != StateQueued || runtime.starts.Load() != 0 {
		t.Fatal("queued recovery crossed occupied capacity", current.Status, runtime.starts.Load())
	}
}

func TestProviderWaitingSurvivesUnavailableTransportAndRecoveryAdmission(t *testing.T) {
	for _, gate := range []string{"transport", "failed_without_stop_proof", "owner_recovery"} {
		t.Run(gate, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newCapacityRuntime(1)
				service, sessions := checkpointService(t, runtime, checkpointRecords(), 1)
				defer service.Shutdown(context.Background())
				original, err := service.Create(t.Context(), capacityRequest("readiness-gate"))
				if err != nil {
					t.Fatal(err)
				}
				waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
				time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
				sessions.mu.Lock()
				switch gate {
				case "transport":
					sessions.record.RuntimeReachable = false
				case "failed_without_stop_proof":
					sessions.record.Status = session.StateFailed
					sessions.record.RuntimeReachable = false
				case "owner_recovery":
					sessions.record.Lifecycle.SchemaVersion = session.LifecycleSchemaVersion
					sessions.record.Lifecycle.OwnerGeneration = 2
					sessions.record.Lifecycle.ResourcesRecoveredGeneration = 1
				}
				sessions.mu.Unlock()
				if err = service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				still := providerRecord(t, service, original.ID, StateRetryWaiting)
				if runtime.starts.Load() != 1 || still.Provider.Attempt != 0 || !still.Provider.NextAttemptAt.Equal(*waiting.Provider.NextAttemptAt) {
					t.Fatal("temporary readiness consumed recovery", still.Provider)
				}
				sessions.mu.Lock()
				sessions.record.Status = session.StateReady
				sessions.record.RuntimeReachable = true
				sessions.record.Lifecycle.ResourcesRecoveredGeneration = sessions.record.Lifecycle.OwnerGeneration
				sessions.mu.Unlock()
				if err = service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				done := providerRecord(t, service, original.ID, StateSucceeded)
				if done.Provider.Attempt != 1 || runtime.starts.Load() != 2 {
					t.Fatal(done.Provider, runtime.starts.Load())
				}
			})
		})
	}
}
