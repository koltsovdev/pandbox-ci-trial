package terminal

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAgentRegistryRouting(t *testing.T) {
	for _, kind := range agents.Kinds() {
		t.Run(kind, func(t *testing.T) {
			agent, _ := agents.Lookup(kind)
			service := newRegistryTerminalService(t, agent)
			record, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "registry-" + kind, LaunchKind: kind, Argv: []string{agent.Launcher}})
			if err != nil || record.LaunchKind != kind {
				t.Fatalf("open=%+v err=%v", record, err)
			}
			projected, err := service.apply(t.Context(), record, runtimeTerminal{ID: record.ID, Generation: record.Generation, Status: StateRunning, RuntimeIncarnation: record.RuntimeIncarnation, ProcessProfileID: record.ProcessProfileID, ProcessProfileDigest: record.ProcessProfileDigest, ProcessSpecDigest: "registry-spec", LaunchKind: kind, DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: kind, Activity: "idle", BindingState: "unbound", ObserverState: "available", ModelState: "pending", EffortState: "pending", RepositoryState: "pending", Revision: 1}})
			if err != nil || projected.Agent == nil || projected.Agent.Kind != kind {
				t.Fatalf("apply=%+v err=%v", projected, err)
			}
		})
	}
}

// newRegistryTerminalService is a terminal service over a ready Sandbox that
// has the agent's tool installed, shut down when the test ends.
func newRegistryTerminalService(t *testing.T, agent agents.Agent) *Service {
	t.Helper()
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	store := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true, Tools: []session.Tool{{Name: agent.ToolID, Version: "1.0.0"}}}}
	sessions, err := session.NewService(store, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(context.Background(), &terminalRepository{records: map[string]Record{}}, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Shutdown)
	return service
}
