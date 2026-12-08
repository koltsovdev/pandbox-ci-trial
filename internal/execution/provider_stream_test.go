package execution

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// CI-V1-NATIVE-REVIEW-SOURCE-UNAVAILABLE (1255 B10): a retry attempt is saved
// as dispatching before the runtime receives its start. A reader at that
// boundary must wait for the attempt instead of ending the stream with the
// runtime's execution_not_found, which HTTP reports as source_unavailable.
func TestProviderStreamWaitsForADispatchingRetryAttempt(t *testing.T) {
	r := dispatchingRetry()
	runtime := newAgentExecutionRuntime()
	runtime.set(r.ID, agentExecution{ID: r.ID, Status: StateFailed, ExitCode: intPointer(1), RuntimeIncarnation: "incarnation", EarliestCursor: 1, LatestCursor: 1, ResourceState: "drained"})
	runtime.output[r.ID] = []agentOutputChunk{stdoutChunk(1, "first attempt\n")}
	repository := checkpointRecords(r)
	service, _ := checkpointService(t, runtime, repository, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var output strings.Builder
	caughtUp, result := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		result <- service.streamProvider(ctx, r, 0, func(frame StreamFrame) error {
			if frame.Output != nil {
				data, _ := base64.StdEncoding.DecodeString(frame.Output.Data)
				output.Write(data)
			}
			if frame.Kind == "caught_up" {
				select {
				case caughtUp <- struct{}{}:
				default:
				}
			}
			return nil
		})
	}()
	select {
	case err := <-result:
		t.Fatalf("stream ended at the dispatching attempt: %v", err)
	case <-caughtUp:
	}
	startRetryAttempt(runtime, repository, r)
	service.notifyProviderChange(r.ID)
	if err := <-result; err != nil {
		t.Fatalf("stream after the attempt started: %v", err)
	}
	if output.String() != "first attempt\nsecond attempt\n" {
		t.Fatalf("output = %q", output.String())
	}
}

func dispatchingRetry() Record {
	r := checkpointJob("capacity-retry", StateDispatching)
	r.Agent = &AgentAnnotation{Kind: "codex"}
	r.RuntimeIncarnation = "incarnation"
	r.LatestCursor = 1
	r.Provider = initialProvider(r)
	r.Provider.Attempts[0].LatestCursor = 1
	r.Provider.Attempt = 1
	r.Provider.Attempts = append(r.Provider.Attempts, ProviderAttempt{ID: providerAttemptID(r, 1), Offset: 1})
	return r
}

func startRetryAttempt(runtime *agentExecutionRuntime, repository *executionRepo, r Record) {
	attempt := r.Provider.Attempts[1].ID
	runtime.set(attempt, agentExecution{ID: attempt, Status: StateSucceeded, ExitCode: intPointer(0), RuntimeIncarnation: "incarnation", EarliestCursor: 1, LatestCursor: 1, ResourceState: "drained"})
	runtime.mu.Lock()
	runtime.output[attempt] = []agentOutputChunk{stdoutChunk(1, "second attempt\n")}
	runtime.mu.Unlock()
	done := r
	done.Status, done.OutputComplete, done.LatestCursor = StateSucceeded, true, 2
	done.Provider = cloneProvider(r.Provider)
	done.Provider.Attempts[1].LatestCursor = 1
	repository.mu.Lock()
	repository.records[r.ID] = done
	repository.mu.Unlock()
}

func stdoutChunk(cursor uint64, text string) agentOutputChunk {
	return agentOutputChunk{Cursor: cursor, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte(text))}
}
