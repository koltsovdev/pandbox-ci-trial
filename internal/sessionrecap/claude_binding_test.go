package sessionrecap

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
	"testing"
)

func TestClaudeRecapNeverFallsBackToOldProviderOrSelection(t *testing.T) {
	repo := &recapRepo{executions: []execution.Record{{ID: "helper", Argv: []string{"echo", "helper"}}, {ID: "claude", Agent: &execution.AgentAnnotation{Kind: "claude", ConversationID: fixtureThread, SelectionRevision: 2}}, {ID: "old-codex", Argv: []string{"codex", "exec", "old"}}}}
	worker := &Worker{Repository: repo}
	s := session.Record{LaunchMode: session.LaunchHeadless, AgentSelection: &session.AgentSelection{Kind: "claude"}, AgentSelectionRevision: 2}
	id, thread, err := worker.headlessThread(context.Background(), s)
	if err != nil || id != "claude" || thread != "claude:"+fixtureThread {
		t.Fatal(id, thread, err)
	}
	s.AgentSelection.Kind = "codex"
	s.AgentSelectionRevision = 3
	_, thread, err = worker.headlessThread(context.Background(), s)
	if err != nil || thread != "" {
		t.Fatal("old conversation resurfaced", thread, err)
	}
	s.AgentSelection.Kind = "claude"
	s.AgentSelectionRevision = 4
	_, thread, err = worker.headlessThread(context.Background(), s)
	if err != nil || thread != "" {
		t.Fatal("return to provider reused old conversation", thread, err)
	}
}
