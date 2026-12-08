package terminal

import (
	"sync/atomic"
	"testing"
	"time"
)

// A new Manager starts with no observations. A status saved by the previous
// Manager must not stay confident when this Manager's first inspect fails.
func TestRestartedManagerExpiresAnUnconfirmedStatusAfterAFailedInspect(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now()
	service.now = func() time.Time { return now }
	var changes atomic.Int32
	service.SetSessionChangeNotifier(func(string, string) { changes.Add(1) })
	observed := now.UTC()
	saved := Record{ID: "terminal", OwnerID: "owner", SessionID: "session", Generation: 1, State: StateRunning, RuntimeIncarnation: "incarnation", LaunchKind: "codex", Agent: &AgentMetadata{Kind: "codex", Activity: "working", Revision: 3, ObservedAt: &observed}}
	repository.records[saved.ID] = saved
	runtime.failInspect.Store(true)
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := service.WorkspaceRecord(saved).Agent; got.Activity != "working" {
		t.Fatalf("status hidden before the recovery budget elapsed: %+v", got)
	}
	now = now.Add(observerFreshness)
	for range 2 {
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := service.WorkspaceRecord(saved).Agent; got.Activity != "unknown" || got.ObserverState != "degraded" || got.StatusReasonCode != "observer_stale" || changes.Load() != 1 {
		t.Fatalf("unconfirmed status after restart = %+v, changes=%d", got, changes.Load())
	}
	relaunched := saved
	relaunched.Generation = 2
	if !service.observeAgent(saved) || service.WorkspaceRecord(saved).Agent.Activity != "working" || service.WorkspaceRecord(relaunched).Agent.Activity != "working" {
		t.Fatal("a confirmation by this Manager did not recover the status, or stale leaked to another identity")
	}
}

func TestAgentFreshnessIsIndependentAndExpiresOnce(t *testing.T) {
	now := time.Now()
	s := &Service{now: func() time.Time { return now }}
	changes := 0
	s.SetSessionChangeNotifier(func(string, string) { changes++ })
	observed := now.UTC()
	a := Record{ID: "a", OwnerID: "owner", SessionID: "s", RuntimeIncarnation: "i", Agent: &AgentMetadata{Kind: "codex", Activity: "working", Revision: 1, ObservedAt: &observed}}
	b := a
	b.ID = "b"
	s.observeAgent(a)
	s.observeAgent(b)
	now = now.Add(observerFreshness + time.Second)
	newObservation := now.UTC()
	b.Agent = &AgentMetadata{Kind: "codex", Activity: "working", Revision: 2, ObservedAt: &newObservation}
	s.observeAgent(b)
	s.expireAgent(a)
	s.expireAgent(a)
	s.expireAgent(b)
	if changes != 1 || s.WorkspaceRecord(a).Agent.Activity != "unknown" || s.WorkspaceRecord(b).Agent.Activity != "working" {
		t.Fatal("one agent renewed another observer or stale was repeated")
	}
	a.Agent = b.Agent
	if !s.observeAgent(a) || s.WorkspaceRecord(a).Agent.Activity != "working" {
		t.Fatal("fresh observation did not recover stale agent")
	}
}

func TestCommandReplyAfterMetadataCompletionKeepsCloseIntent(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	current := Record{ID: "terminal", SessionID: "session", Generation: 1, State: StateStopping, RuntimeIncarnation: "incarnation", CloseOperationID: "close"}
	completed := current
	completed.State = StateEnded
	repository.records[current.ID] = completed
	projected, err := service.apply(t.Context(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateEnded, RuntimeIncarnation: current.RuntimeIncarnation})
	if err != nil || projected.State != StateEnded || projected.ClosedAt == nil {
		t.Fatalf("late command reply lost close: %+v %v", projected, err)
	}
	projected, err = service.apply(t.Context(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation})
	if err != nil || projected.State != StateEnded {
		t.Fatalf("late observation rewound completion: %+v %v", projected, err)
	}
}

func TestSandboxHeartbeatConfirmsClaudeWithoutRenewingItsCodexNeighbor(t *testing.T) {
	now := time.Now()
	service := &Service{now: func() time.Time { return now }}
	changes := 0
	service.SetSessionChangeNotifier(func(string, string) { changes++ })
	observed := now.UTC()
	claude := Record{ID: "claude", OwnerID: "owner", SessionID: "session", RuntimeIncarnation: "incarnation", State: StateRunning, Agent: &AgentMetadata{Kind: "claude", Activity: "idle", Revision: 7, ObservedAt: &observed}}
	codex := claude
	codex.ID = "codex"
	codex.Agent = &AgentMetadata{Kind: "codex", Activity: "working", Revision: 7, ObservedAt: &observed}
	service.observeAgent(claude)
	service.observeAgent(codex)
	monitor := &sandboxMonitor{records: map[string]Record{claude.ID: claude, codex.ID: codex}}
	for range 4 {
		now = now.Add(observerFreshness / 2)
		service.confirmSandboxAgents(monitor, []string{claude.ID})
	}
	if got := service.WorkspaceRecord(claude).Agent; got.Activity != "idle" || got.Revision != 7 || !got.ObservedAt.Equal(observed) {
		t.Fatalf("quiet Claude confirmation lost freshness or changed semantic metadata: %+v", got)
	}
	if service.WorkspaceRecord(codex).Agent.Activity != "unknown" || changes != 1 {
		t.Fatal("Claude heartbeat renewed its missing neighbor or repeated stale publication")
	}
	now = now.Add(observerFreshness)
	service.confirmSandboxAgents(monitor, nil)
	service.confirmSandboxAgents(monitor, nil)
	if service.WorkspaceRecord(claude).Agent.Activity != "unknown" || changes != 2 {
		t.Fatal("missing Claude confirmation did not expire exactly once")
	}
	service.confirmSandboxAgents(monitor, []string{claude.ID})
	if service.WorkspaceRecord(claude).Agent.Activity != "idle" || changes != 3 {
		t.Fatal("Claude confirmation did not recover the stale observer")
	}
}
