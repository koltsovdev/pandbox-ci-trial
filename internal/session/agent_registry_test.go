package session

import (
	"context"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// catalogSelection is the first model and effort V1 offers for an agent kind.
func catalogSelection(kind string) AgentSelection {
	agent, _ := agents.Lookup(kind)
	return AgentSelection{Kind: kind, Model: agent.Models[0].ID, Effort: agent.Efforts[0].ID}
}

func TestAgentRegistryRouting(t *testing.T) {
	for _, kind := range agents.Kinds() {
		t.Run(kind, func(t *testing.T) {
			agent, _ := agents.Lookup(kind)
			service := newRegistrySessionService(t, agent)
			request := CreateRequest{OwnerID: "owner", IdempotencyKey: "registry-" + kind, ProfileID: environment.DefaultProfileID, ProfileRevision: 1, AgentFullAccess: true, Capabilities: []string{agent.Capability}, InitialTerminal: &InitialTerminalIntent{OperationID: "initial", Title: agent.Label, LaunchKind: kind, Argv: []string{agent.Launcher}, WorkingDir: "/workspace"}}
			record, err := service.Create(context.Background(), request)
			if err != nil || record.InitialTerminal == nil || record.InitialTerminal.LaunchKind != kind || !hasCapability(record.Capabilities, agent.Capability) {
				t.Fatalf("create=%+v err=%v", record, err)
			}
			if len(record.Tools) != 1 || record.Tools[0].Name != agent.ToolID || !record.Tools[0].FullAccess {
				t.Fatalf("agent permission binding=%+v", record.Tools)
			}
			request.IdempotencyKey += "-headless"
			request.InitialTerminal = nil
			request.LaunchMode = LaunchHeadless
			selection := catalogSelection(kind)
			request.AgentSelection = &selection
			headless, err := service.Create(context.Background(), request)
			if err != nil || headless.AgentSelection == nil || headless.AgentSelection.Kind != kind {
				t.Fatalf("headless=%+v err=%v", headless, err)
			}
		})
	}
}

// newRegistrySessionService is a session service whose ready default profile
// provides the agent's tool.
func newRegistrySessionService(t *testing.T, agent agents.Agent) *Service {
	t.Helper()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repository, environment.Tool{ID: agent.ToolID, Version: "1.0.0"})
	service, err := NewService(repository, &fakeRuntime{repository: repository}, passProvisioner{}, fixedImages("base-image"))
	if err != nil {
		t.Fatal(err)
	}
	return service
}
