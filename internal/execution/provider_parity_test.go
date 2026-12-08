package execution

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// parityRuntime answers the two runtime outcomes the generic lifecycle already
// handles: a start rejected before acceptance and a cancel for an attempt the
// runtime never received.
type parityRuntime struct {
	*agentExecutionRuntime
	rejectStart bool
}
type parityBridge struct {
	*agentExecutionBridge
	runtime *parityRuntime
}

const parityRejection = "process specification is invalid"

func (r *parityRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	return &parityBridge{agentExecutionBridge: bridge.(*agentExecutionBridge), runtime: r}, err
}
func (b *parityBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	if reply := b.runtime.reply(request); reply != nil {
		b.queue <- reply
		return nil
	}
	return b.agentExecutionBridge.Send(ctx, value)
}
func (r *parityRuntime) reply(request map[string]any) map[string]any {
	r.mu.Lock()
	id, _ := request["execution_id"].(string)
	_, known := r.executions[id]
	r.mu.Unlock()
	switch {
	case request["type"] == "execution.start" && r.rejectStart:
		return map[string]any{"type": "error", "request_id": request["request_id"], "code": "invalid_process_spec", "message": parityRejection, "retryable": false, "acceptance": appRuntime.AgentAcceptanceRejectedBeforeAcceptance}
	case request["type"] == "execution.cancel" && !known:
		return map[string]any{"type": "error", "request_id": request["request_id"], "code": "execution_not_found", "message": "missing"}
	}
	return nil
}

func TestProviderCancelOfAnUndispatchedAttemptIsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := providerAttemptRecord("undispatched-cancel", 1, StateCanceling)
		runtime := &parityRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
		service, _ := checkpointService(t, runtime, checkpointRecords(r), 1)
		defer service.Shutdown(context.Background())
		_ = service.Reconcile(t.Context())
		done := providerRecord(t, service, r.ID, StateCanceled)
		if done.Reason != "canceled_before_dispatch" || done.Provider.Phase != "canceled" {
			t.Fatalf("undispatched cancel ended reason=%s phase=%s", done.Reason, done.Provider.Phase)
		}
	})
}

func TestProviderStartRejectionKeepsItsCause(t *testing.T) {
	runtime := &parityRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), rejectStart: true}
	service, _ := checkpointService(t, runtime, checkpointRecords(), 1)
	created, _ := service.Create(t.Context(), capacityRequest("rejected-start"))
	failed := providerRecord(t, service, created.ID, StateFailed)
	if failed.Reason != "start_rejected" || failed.Failure != parityRejection {
		t.Fatalf("start rejection reason=%s failure=%q", failed.Reason, failed.Failure)
	}
}

// observingSessionRepo keeps the last sandbox execution observation.
type observingSessionRepo struct {
	*executionSessionRepo
	observed sync.Mutex
	last     *appRuntime.ExecutionObservation
}

func (r *observingSessionRepo) SetRuntimeExecutionObservationProjection(_ context.Context, _ string, _ appRuntime.Sandbox, _ int, observation *appRuntime.ExecutionObservation, _ time.Time) (bool, error) {
	r.observed.Lock()
	defer r.observed.Unlock()
	r.last = observation
	return true, nil
}

func TestProviderSandboxObservationNamesTheLogicalExecution(t *testing.T) {
	r := providerAttemptRecord("observed-turn", 1, StateRunning)
	attempt := providerProcess(r).ID
	runtime := newAgentExecutionRuntime()
	pendingSince := time.Date(2026, 11, 5, 0, 30, 53, 0, time.UTC)
	runtime.set(attempt, agentExecution{ID: attempt, RuntimeIncarnation: "incarnation", Status: StateRunning, Observation: &Observation{ExecutionID: attempt, State: "progressing", PendingBoundary: "provider_tool_pending", PendingSince: &pendingSince, PendingOperations: []appRuntime.PendingOperation{{Boundary: "provider_tool_pending", StartedAt: pendingSince}}}})
	sessions := &observingSessionRepo{executionSessionRepo: &executionSessionRepo{record: agentSessionRecord()}}
	sessionService, _ := session.NewService(sessions, runtime, executionProvisioner{}, executionImages{})
	service, err := NewService(checkpointRecords(r), sessionService, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.refreshAgentActivity(t.Context(), sessions.record); err != nil {
		t.Fatal(err)
	}
	if sessions.last == nil || sessions.last.ExecutionID != r.ID {
		t.Fatalf("sandbox observation names %+v, want logical execution %s", sessions.last, r.ID)
	}
	if sessions.last.PendingSince == nil || !sessions.last.PendingSince.Equal(pendingSince) || len(sessions.last.PendingOperations) != 1 || sessions.last.PendingBoundary != "provider_tool_pending" {
		t.Fatalf("sandbox observation lost the pending operation: %+v", sessions.last)
	}
}
