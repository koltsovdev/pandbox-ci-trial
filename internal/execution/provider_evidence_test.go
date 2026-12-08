package execution

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func evidenceExecution(id, fault string, running bool) (agentExecution, []agentOutputChunk) {
	lines := `{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}` + "\n"
	if fault == "thread" {
		lines += `{"type":"thread.started","thread_id":"22222222-2222-4222-8222-222222222222"}` + "\n"
	}
	lines += `{"type":"error","message":"` + capacityMessage + `"}` + "\n"
	remote := completeAgentExecutionProfile(agentExecution{ID: id, RuntimeIncarnation: "incarnation", Status: StateFailed, OutputComplete: true, ResourceState: "drained", LatestCursor: 1})
	if running {
		remote.Status = StateRunning
		remote.OutputComplete = false
		remote.ResourceState = "running"
	}
	data := base64.StdEncoding.EncodeToString([]byte(lines))
	if fault == "output" {
		data = "not-base64!"
	}
	if fault == "profile" {
		remote.ProcessProfileDigest = strings.Repeat("c", 64)
	}
	return remote, []agentOutputChunk{{Cursor: 1, Stream: "stdout", Data: data}}
}

func TestProviderPermanentEvidenceFailureCompletesWithoutRetry(t *testing.T) {
	for _, fault := range []string{"thread", "output", "profile"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newAgentExecutionRuntime()
				r := checkpointJob("invalid-evidence", StateRunning)
				r.Agent = &AgentAnnotation{Kind: "codex"}
				r.Provider = initialProvider(r)
				r.RuntimeIncarnation = "incarnation"
				r.ProcessProfileID = "sandbox-user-v1"
				r.ProcessProfileDigest = strings.Repeat("a", 64)
				remote, output := evidenceExecution(r.ID, fault, false)
				runtime.set(r.ID, remote)
				runtime.output[r.ID] = output
				repository := checkpointRecords(r)
				service, _ := checkpointService(t, runtime, repository, 1)
				defer service.Shutdown(context.Background())
				if err := service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				done := providerRecord(t, service, r.ID, StateFailed)
				if done.Reason != "recovery_required" || !done.Provider.EvidenceInvalid || done.Provider.NextAttemptAt != nil || done.Provider.ReasonCode != "" {
					t.Fatal(done)
				}
				time.Sleep(2 * time.Hour)
				if err := service.Reconcile(t.Context()); err != nil || runtime.starts.Load() != 0 {
					t.Fatal("invalid evidence authorized retry", err)
				}
				other, err := service.Create(t.Context(), capacityRequest("admission-after-evidence"))
				if err != nil {
					t.Fatal("completion pinned admission", err)
				}
				providerRecord(t, service, other.ID, StateSucceeded)
			})
		})
	}
}

func TestProviderInvalidEvidenceKeepsLiveOutputProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newAgentExecutionRuntime()
		r := checkpointJob("invalid-live-output", StateRunning)
		r.Agent = &AgentAnnotation{Kind: "codex"}
		r.Provider = initialProvider(r)
		r.RuntimeIncarnation = "incarnation"
		remote, output := evidenceExecution(r.ID, "thread", true)
		runtime.set(r.ID, remote)
		runtime.output[r.ID] = output
		repository := checkpointRecords(r)
		service, _ := checkpointService(t, runtime, repository, 1)
		budget := &quietOutputBudget{}
		service.SetOutputBudget(budget)
		defer service.Shutdown(context.Background())
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if current, _ := repository.ExecutionByID(t.Context(), r.ID); !current.Provider.EvidenceInvalid {
			t.Fatal("evidence was not invalidated")
		}
		changed, detach := service.subscribeProviderChanges(r.ID)
		defer detach()
		ensured := budget.calls.Load()
		// The process keeps writing after its evidence became unusable.
		runtime.mu.Lock()
		runtime.output[r.ID] = append(runtime.output[r.ID], agentOutputChunk{Cursor: 2, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("progress\n"))})
		remote = runtime.executions[r.ID]
		remote.LatestCursor = 2
		remote.OutputPendingBytes = 64
		runtime.executions[r.ID] = remote
		runtime.mu.Unlock()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-changed:
		default:
			t.Fatal("stream readers were not notified of new output")
		}
		current, _ := repository.ExecutionByID(t.Context(), r.ID)
		if current.Status != StateRunning || current.LatestCursor != 2 || current.OutputPendingBytes != 64 {
			t.Fatal("running progress was not projected", current.Status, current.LatestCursor, current.OutputPendingBytes)
		}
		if budget.calls.Load() == ensured {
			t.Fatal("pending output did not maintain its budget")
		}
		runtime.mu.Lock()
		remote = runtime.executions[r.ID]
		remote.OutputPendingBytes = 0
		runtime.executions[r.ID] = remote
		runtime.mu.Unlock()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		<-changed
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-changed:
			t.Fatal("an unchanged process was projected again")
		default:
		}
	})
}

func TestProviderInvalidEvidenceCancellationAndDeadlineAcrossRestart(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "deadline"}[deadline], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runtime := newAgentExecutionRuntime()
				r := checkpointJob("invalid-live-evidence", StateRunning)
				r.Agent = &AgentAnnotation{Kind: "codex"}
				r.Provider = initialProvider(r)
				r.RuntimeIncarnation = "incarnation"
				if deadline {
					at := time.Now().Add(time.Minute)
					r.DeadlineAt = &at
				}
				remote, output := evidenceExecution(r.ID, "thread", true)
				runtime.set(r.ID, remote)
				runtime.output[r.ID] = output
				repository := checkpointRecords(r)
				service, _ := checkpointService(t, runtime, repository, 1)
				if err := service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				for range 3000 {
					current, _ := repository.ExecutionByID(t.Context(), r.ID)
					if current.Provider.EvidenceInvalid {
						break
					}
					time.Sleep(time.Millisecond)
				}
				current, _ := repository.ExecutionByID(t.Context(), r.ID)
				if !current.Provider.EvidenceInvalid {
					t.Fatal("evidence invalidity not durable")
				}
				if err := service.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				recovered, _ := checkpointService(t, runtime, repository, 1)
				defer recovered.Shutdown(context.Background())
				if err := recovered.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				want := StateCanceled
				if deadline {
					time.Sleep(time.Minute)
					want = StateFailed
				} else if err := recovered.Cancel(t.Context(), "owner", r.ID); err != nil {
					t.Fatal(err)
				}
				done := providerRecord(t, recovered, r.ID, want)
				if deadline && done.Reason != "deadline_exceeded" {
					t.Fatal(done.Reason)
				}
				if done.ResourceState != "drained" || runtime.starts.Load() != 0 || done.Provider.NextAttemptAt != nil {
					t.Fatal(done)
				}
			})
		})
	}
}
