package conversation

import (
	"fmt"
	"testing"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// restartingPeer crashes the Codex peer of a running pair and keeps its
// restart waiting for what the crashed process left (resources held):
// the peer stays restarting until releaseRestart.
func restartingPeer(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t, "claude", "codex")
	crashed := h.executionOf(Peer)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
	h.executions.end(crashed, 1)
	h.eventually("restarting", func() bool {
		stored := h.storedParticipant(Peer)
		return stored.State == AgentRestarting && stored.ProcessEnded && len(stored.Retiring) == 1
	})
	return h, crashed
}

// releaseRestart releases what the crashed process left: the restart runs.
func (h *harness) releaseRestart() {
	h.t.Helper()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = false, false })
	h.eventually("restarted", func() bool {
		h.onRunner(func(r *runner) { r.housekeeping() })
		return h.snapshot().View(Peer).State == AgentReady
	})
}

// A partner message to a restarting participant is
// accepted and waits in its inbox; it is delivered once the restart is
// ready, exactly once, also across a Manager restart in between.
func TestPartnerMessageWaitsForARestartingPeer(t *testing.T) {
	for _, managerRestart := range []bool{false, true} {
		t.Run(fmt.Sprintf("manager restart %v", managerRestart), func(t *testing.T) {
			h, crashed := restartingPeer(t)
			id := h.partnerMessage("r1", "while you restart")
			if managerRestart {
				h.restart()
				h.attached(Primary)
				if inbox := h.peerInbox(); len(inbox) != 1 || inbox[0] != MessageAccepted {
					t.Fatalf("after the Manager restart the inbox is %v", inbox)
				}
			}
			h.releaseRestart()
			h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
			h.eventually("its turn ended", func() bool { return h.snapshot().View(Peer).State == AgentReady })
			next := h.executionOf(Peer)
			delivered := h.eventsOf(EventMessageDelivered)
			if next == crashed || delivered[0].Data["message_id"] != id || h.inputsWith(next, "while you restart") != 1 || len(delivered) != 1 {
				t.Fatalf("delivered %+v by %s, %d writes", delivered, next, h.inputsWith(next, "while you restart"))
			}
		})
	}
}

// While the recipient restarts, queue_limit bounds the
// partner messages that wait for it.
func TestQueueLimitBoundsPartnerMessagesToARestartingPeer(t *testing.T) {
	h, _ := restartingPeer(t)
	assertBurstDecisions(t, h.sendBurst(Primary, messageQueueLimit+1), messageQueueLimit, "queue_full")
}

// A partner message accepted while the recipient
// restarts is dropped, and its sender told, once the restart budget runs
// out; one to a participant that is unavailable (budget spent, failed
// start) is still refused with peer_unavailable.
func TestPartnerMessageToARestartThatRunsOutOfBudget(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	for crash := 1; crash < restartBudget; crash++ {
		id := h.executionOf(Peer)
		h.executions.end(id, 1)
		h.eventually("restarted", func() bool { return h.executionOf(Peer) != id && h.snapshot().View(Peer).State == AgentReady })
	}
	// The last allowed restart never finishes its handshake.
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
	last := h.executionOf(Peer)
	h.executions.end(last, 1)
	h.eventually("last restart starting", func() bool {
		return h.executionOf(Peer) != last && h.snapshot().View(Peer).State == AgentRestarting
	})
	id := h.partnerMessage("r1", "wait for me")
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
	dropped := h.eventsOf(EventMessageDropped)
	if len(dropped) != 1 || dropped[0].Data["message_id"] != id || dropped[0].Data["reason"] != "agent_unavailable" {
		t.Fatalf("dropped = %+v\n%s", dropped, h.describeEvents())
	}
	h.eventually("sender told", func() bool {
		notices := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))
		return len(notices) == 1
	})
	primary := h.executionOf(Primary)
	h.executions.sendToPeer(primary, "r2", "are you there?")
	h.eventually("decided", func() bool { return len(h.executions.process(primary).replies) == 2 })
	if got := h.executions.process(primary).replies[1]; got.OK || got.Code != "peer_unavailable" || h.snapshot().View(Peer).StateReason != "restart_budget_exhausted" {
		t.Fatalf("partner message to an unavailable peer (%s) = %+v", h.snapshot().View(Peer).StateReason, got)
	}
}

// A peer whose restart was refused for good is
// unavailable (start_failed), and its partner's messages are refused. (A
// refusal for now waits: wait_test.go.)
func TestPartnerMessageToAFailedStartIsRefused(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrUnsupportedRuntime })
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
	primary := h.executionOf(Primary)
	h.executions.sendToPeer(primary, "r1", "are you there?")
	h.eventually("decided", func() bool { return len(h.executions.process(primary).replies) == 1 })
	if got := h.executions.process(primary).replies[0]; got.OK || got.Code != "peer_unavailable" || h.snapshot().View(Peer).StateReason != "start_failed" {
		t.Fatalf("partner message to a failed start (%s) = %+v", h.snapshot().View(Peer).StateReason, got)
	}
}
