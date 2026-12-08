package execution

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAgentRegistryRouting(t *testing.T) {
	for _, kind := range agents.Kinds() {
		t.Run(kind, func(t *testing.T) {
			service := newRegistryExecutionService(t)
			record, err := service.Create(t.Context(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "registry-" + kind, Argv: []string{"/bin/true"}, Agent: &AgentAnnotation{Kind: kind, Model: "test", Effort: "default"}})
			if err != nil || record.Agent == nil || record.Agent.Kind != kind {
				t.Fatalf("execution=%+v err=%v", record, err)
			}
		})
	}
}

// newRegistryExecutionService is an execution service over a ready agent
// Sandbox, shut down when the test ends.
func newRegistryExecutionService(t *testing.T) *Service {
	t.Helper()
	runtime := newAgentExecutionRuntime()
	sessions, err := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(&executionRepo{records: map[string]Record{}, keys: map[string]string{}}, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return service
}
