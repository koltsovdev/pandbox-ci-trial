package execution

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAgentAnnotationPreservesHistoricalFingerprint(t *testing.T) {
	request := CreateRequest{Argv: []string{"echo", "ok"}, WorkingDir: "/workspace/repo"}
	got, err := executionFingerprint(request)
	old := fmt.Sprintf("%x", sha256.Sum256([]byte(`{"argv":["echo","ok"],"working_dir":"/workspace/repo","environment":null}`)))
	if err != nil || got != old {
		t.Fatalf("old accepted request changed identity: %s %s %v", got, old, err)
	}
	request.Agent = &AgentAnnotation{Kind: "claude", Model: "opus", Effort: "high", ConversationID: "native", SelectionRevision: 2}
	annotated, _ := executionFingerprint(request)
	request.Agent.ConversationID = "another"
	changed, _ := executionFingerprint(request)
	if annotated == old || annotated == changed {
		t.Fatal("agent binding is not frozen in idempotent identity")
	}
}

func TestExecutionAdmissionConflictsOnChangedAgentAnnotation(t *testing.T) {
	for _, historical := range []bool{false, true} {
		t.Run(fmt.Sprint("historical=", historical), func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
			repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "annotation", Argv: []string{"/bin/true"}}
			annotation := AgentAnnotation{Kind: "claude", Model: "opus", Effort: "high", ConversationID: "native", SelectionRevision: 2}
			if !historical {
				request.Agent = &annotation
			}
			accepted, err := service.Create(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if replay, err := service.Create(context.Background(), request); err != nil || replay.ID != accepted.ID {
				t.Fatalf("exact replay: %+v %v", replay, err)
			}
			for _, field := range []string{"presence", "kind", "model", "effort", "conversation", "revision"} {
				changed := annotation
				retry := request
				retry.Agent = &changed
				switch field {
				case "presence":
					if !historical {
						retry.Agent = nil
					}
				case "kind":
					changed.Kind = "codex"
				case "model":
					changed.Model = "sonnet"
				case "effort":
					changed.Effort = "low"
				case "conversation":
					changed.ConversationID = "other"
				case "revision":
					changed.SelectionRevision++
				}
				if _, err := service.Create(context.Background(), retry); !errors.Is(err, ErrInvalidInput) {
					t.Errorf("%s collision = %v", field, err)
				}
			}
			waitAgentState(t, service, accepted.ID, StateSucceeded)
			if runtime.starts.Load() != 1 {
				t.Fatal("retry dispatched a different request")
			}
		})
	}
}
