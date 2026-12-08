package conversation

import (
	"testing"
)

// A message waiting for a restarting agent when that agent spends its last
// restart is reported as dropped, not left pending forever.
func TestQueuedMessageIsDroppedWhenTheRestartBudgetRunsOut(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	for crash := 1; crash < restartBudget; crash++ {
		id := h.executionOf(Peer)
		h.executions.end(id, 1)
		h.eventually("restarted", func() bool { return h.executionOf(Peer) != id && h.snapshot().View(Peer).State == AgentReady })
	}
	// The last allowed restart never finishes its handshake, so input queues.
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
	last := h.executionOf(Peer)
	h.executions.end(last, 1)
	h.eventually("last restart starting", func() bool {
		return h.executionOf(Peer) != last && h.snapshot().View(Peer).State == AgentRestarting
	})
	sent, err := h.send(freshKey(), Peer, "wait for me")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
	dropped := h.eventsOf(EventMessageDropped)
	if len(dropped) != 1 || dropped[0].Data["message_id"] != id || dropped[0].Data["reason"] != "agent_unavailable" {
		t.Fatalf("dropped = %+v\n%s", dropped, h.describeEvents())
	}
	if reason := h.snapshot().View(Peer).StateReason; reason != "restart_budget_exhausted" {
		t.Fatalf("reason = %s", reason)
	}
}
