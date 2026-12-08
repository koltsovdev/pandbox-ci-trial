package execution

import "testing"

func TestReviewerRuntimeLossClosesUnavailableOutputBoundary(t *testing.T) {
	record := checkpointJob("job", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	record.ResourceState = "active"
	repository := checkpointRecords(record)
	runtime := newAgentExecutionRuntime()
	service, sessions := checkpointService(t, runtime, repository, 4)
	sessions.record.RuntimeIncarnation = "replacement"
	lost, err := service.reconcileAgentExecution(t.Context(), sessions.record, record)
	if err != nil || lost.Status != StateLost {
		t.Fatalf("lost=%+v err=%v", lost, err)
	}
	got, err := service.Get(t.Context(), record.OwnerID, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	var terminal *StreamState
	err = service.Stream(t.Context(), record.OwnerID, record.ID, 0, func(frame StreamFrame) error {
		if frame.Kind == "terminal" {
			terminal = frame.State
		}
		return nil
	})
	if err != nil || terminal == nil {
		t.Fatalf("stream terminal=%+v error=%v", terminal, err)
	}
	t.Logf("same execution: GET complete=%t unavailable=%t; SSE terminal complete=%t unavailable=%t", got.OutputComplete, got.OutputUnavailable, terminal.OutputComplete, terminal.OutputUnavailable)
	if !got.OutputComplete || !got.OutputUnavailable {
		t.Fatalf("lost runtime cannot finish capture, but GET leaves an open boundary: status=%s output_complete=%t output_unavailable=%t", got.Status, got.OutputComplete, got.OutputUnavailable)
	}
}

func TestTerminalPendingOutputWaitsForAvailableRuntime(t *testing.T) {
	record := checkpointJob("pending", StateSucceeded)
	record.RuntimeIncarnation, record.ResourceState = "incarnation", "retained"
	runtime := newAgentExecutionRuntime()
	runtime.executions[record.ID] = agentExecution{ID: record.ID, RuntimeIncarnation: "incarnation", Status: StateSucceeded, ResourceState: "retained", OutputComplete: false, LatestCursor: 4}
	repository := checkpointRecords(record)
	service, _ := checkpointService(t, runtime, repository, 1)
	got, err := service.Get(t.Context(), record.OwnerID, record.ID)
	if err != nil || got.OutputComplete || got.OutputUnavailable || got.LatestCursor != 4 {
		t.Fatalf("available pending output closed: %+v %v", got, err)
	}
	runtime.mu.Lock()
	value := runtime.executions[record.ID]
	value.OutputComplete = true
	runtime.executions[record.ID] = value
	runtime.mu.Unlock()
	got, err = service.Get(t.Context(), record.OwnerID, record.ID)
	if err != nil || !got.OutputComplete || got.OutputUnavailable {
		t.Fatalf("real barrier not projected: %+v %v", got, err)
	}
}

func TestCanceledBeforeDispatchHasAnEmptyCompleteOutput(t *testing.T) {
	record := checkpointJob("cancel-before-start", StateCanceling)
	record.RuntimeIncarnation = "incarnation"
	runtime := newAgentExecutionRuntime()
	service, sessions := checkpointService(t, runtime, checkpointRecords(record), 1)
	got, err := service.reconcileAgentExecution(t.Context(), sessions.record, record)
	if err != nil || got.Status != StateCanceled || !got.OutputComplete || got.OutputUnavailable {
		t.Fatalf("undispatched cancellation: %+v %v", got, err)
	}
	// No runtime execution exists, and the empty output does not need one.
	got, err = service.Get(t.Context(), record.OwnerID, record.ID)
	if err != nil || !got.OutputComplete || got.OutputUnavailable {
		t.Fatalf("GET: %+v %v", got, err)
	}
	var terminal *StreamState
	err = service.Stream(t.Context(), record.OwnerID, record.ID, 0, func(frame StreamFrame) error {
		if frame.Kind == "terminal" {
			terminal = frame.State
		}
		return nil
	})
	if err != nil || terminal == nil || !terminal.OutputComplete || terminal.OutputUnavailable {
		t.Fatalf("SSE: %+v %v", terminal, err)
	}
}
