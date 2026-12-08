package execution

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

func TestProviderProjectionPreservesObservationAndFailure(t *testing.T) {
	r := checkpointJob("logical-turn", StateRunning)
	r.Agent = &AgentAnnotation{Kind: "codex"}
	r.Provider = initialProvider(r)
	r.RuntimeIncarnation = "incarnation"
	r.Provider.Attempt = 1
	r.Provider.Attempts = append(r.Provider.Attempts, ProviderAttempt{ID: "retry-process", Offset: 3})
	repository := checkpointRecords(r)
	service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 1)
	now := time.Now().UTC()
	remote := agentExecution{ID: "retry-process", RuntimeIncarnation: "incarnation", Status: StateRunning, Failure: "provider failure detail", Observation: &Observation{ExecutionID: "retry-process", State: "no_progress", LastProgressAt: &now}}
	if err := service.projectProviderProgress(t.Context(), r, remote, false); err != nil {
		t.Fatal(err)
	}
	got, _ := repository.ExecutionByID(t.Context(), r.ID)
	if got.Failure != remote.Failure || got.Observation == nil || got.Observation.State != "no_progress" || !got.Observation.LastProgressAt.Equal(now) || got.Observation.ExecutionID != r.ID {
		t.Fatal(got)
	}
	if remote.Observation.ExecutionID != "retry-process" {
		t.Fatal("runtime evidence was mutated")
	}
	remote.Status = StateFailed
	remote.OutputComplete = true
	remote.ResourceState = "drained"
	remote.Observation = nil
	if err := service.projectProviderProgress(t.Context(), r, remote, true); err != nil {
		t.Fatal(err)
	}
	got, _ = repository.ExecutionByID(t.Context(), r.ID)
	if got.Status != StateFailed || got.Failure != remote.Failure || got.Observation == nil {
		t.Fatal("terminal projection lost evidence", got)
	}
}

func TestProviderCancelRecordsOneStopAudit(t *testing.T) {
	for _, state := range []State{StateRunning, StateRetryWaiting, StateQueued} {
		t.Run(string(state), func(t *testing.T) {
			r := checkpointJob("audit-turn", state)
			r.Agent = &AgentAnnotation{Kind: "codex"}
			r.Provider = initialProvider(r)
			r.RuntimeIncarnation = "incarnation"
			runtime := newAgentExecutionRuntime()
			runtime.set(r.ID, agentExecution{ID: r.ID, RuntimeIncarnation: "incarnation", Status: StateRunning})
			service, _ := checkpointService(t, runtime, checkpointRecords(r), 1)
			var logs bytes.Buffer
			audit := observability.NewRecorder(slog.New(slog.NewTextHandler(&logs, nil)), "installation")
			service.SetAuditRecorder(audit)
			for range 2 {
				if err := service.Cancel(t.Context(), r.OwnerID, r.ID); err != nil {
					t.Fatal(err)
				}
			}
			if audit.Snapshot().AuditEventsTotal != 1 || !strings.Contains(logs.String(), "execution_stop_requested") || !strings.Contains(logs.String(), r.ID) {
				t.Fatal("stop request missing or duplicated", logs.String())
			}
		})
	}
}

func TestProviderStreamLogsAttachAndGap(t *testing.T) {
	r := checkpointJob("logged-stream", StateFailed)
	r.Agent = &AgentAnnotation{Kind: "codex"}
	r.Provider = initialProvider(r)
	r.RuntimeIncarnation = "retired"
	r.LatestCursor = 3
	r.OutputComplete = true
	service, _ := checkpointService(t, newAgentExecutionRuntime(), checkpointRecords(r), 1)
	var logs bytes.Buffer
	service.logger = slog.New(slog.NewTextHandler(&logs, nil))
	var gaps, terminals int
	if err := service.streamProvider(t.Context(), r, 0, func(frame StreamFrame) error {
		if frame.Gap != nil {
			gaps++
		}
		if frame.Kind == "terminal" {
			terminals++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if gaps != 1 || terminals != 1 || !strings.Contains(logs.String(), "execution_stream_attached") || !strings.Contains(logs.String(), "execution_stream_gap") || !strings.Contains(logs.String(), "missing_through=3") {
		t.Fatal("stream diagnostics missing", logs.String())
	}
}
