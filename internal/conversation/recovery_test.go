package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// restart replaces the Manager: the old service ends, a new one re-adopts the
// open pairs from the repository.
func (h *harness) restart() {
	h.t.Helper()
	h.restartAfter(nil)
}

// restartAfter is restart that runs between once the old service ended and
// before the new one starts: a fault changed there is never one the new
// Manager sees.
func (h *harness) restartAfter(between func()) {
	h.t.Helper()
	h.service.Close()
	if between != nil {
		between()
	}
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func TestPeerRequestIsAppliedOnceAcrossManagerRestart(t *testing.T) {
	for _, c := range []struct {
		name string
		// before runs ahead of the request: a partial stdout line keeps the
		// cursor before the request, so the replay reaches it again.
		before func(h *harness, id string)
	}{
		{"cursor after the request", func(*harness, string) {}},
		{"request inside a partial stdout line", func(h *harness, id string) { h.executions.push(id, "stdout", `{"type":"system",`) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			primaryID := h.executionOf(Primary)
			c.before(h, primaryID)
			h.executions.sendToPeer(primaryID, "req-1", "first")
			h.eventually("first delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
			h.restart()
			// A later request marks the point where the replay is done.
			h.executions.sendToPeer(primaryID, "req-2", "second")
			h.eventually("second delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) >= 2 })
			messages := h.eventsOf(EventMessage)
			if len(messages) != 2 || messages[0].Data["text"] != "first" || messages[1].Data["text"] != "second" {
				t.Fatalf("messages after restart:\n%s", h.describeEvents())
			}
			// A repeated answer to req-1 must carry the original decision.
			for _, reply := range h.executions.process(primaryID).replies {
				if !reply.OK || (reply.MessageID != messages[0].Data["message_id"] && reply.MessageID != messages[1].Data["message_id"]) {
					t.Fatalf("replies = %+v", h.executions.process(primaryID).replies)
				}
			}
		})
	}
}

func TestStartupRecoveryRetriesUntilTheStoreAnswers(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failLists = 1 << 30 })
	h.service = h.newService()
	h.service.recoveryRetry = time.Millisecond
	if err := h.service.Recover(context.Background()); err == nil {
		t.Fatal("the first recovery attempt must report the store failure")
	}
	if _, err := h.send(freshKey(), Primary, "x"); !errors.Is(err, ErrRecovering) {
		t.Fatalf("input before recovery = %v, want ErrRecovering", err)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); !errors.Is(err, ErrRecovering) {
		t.Fatalf("stop before recovery = %v, want ErrRecovering", err)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failLists = 1 })
	h.eventually("adopted after a retry", func() bool { return h.runner() != nil })
	if _, err := h.send(freshKey(), Primary, "after recovery"); err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
}

// crashAfterAcceptedStart restarts the primary process and loses every save
// that would record the new generation's execution ID, then ends the Manager:
// the store holds a start whose execution was accepted but never recorded.
// A Codex start is retired then (its handshake state was in memory); a
// Claude one is continued.
func (h *harness) crashAfterAcceptedStart() (accepted string) {
	h.t.Helper()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			return p.Participants[0].Generation == 2 && p.Participants[0].ExecutionID != ""
		}
	})
	h.executions.end(h.executionOf(Primary), 1)
	// Accepted in memory only: readers see the stored state.
	h.eventually("restart accepted", func() bool {
		accepted := false
		h.onRunner(func(r *runner) { accepted = r.conv.Participant(Primary).ExecutionID == "exec-3" })
		return accepted
	})
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	if stored := h.stored().View(Primary); stored.Generation != 2 || stored.ExecutionID != "" {
		h.t.Fatalf("stored primary = generation %d execution %q, want an unrecorded start", stored.Generation, stored.ExecutionID)
	}
	return "exec-3"
}

// A Claude start the previous Manager did not finish holds no
// handshake: it is continued with the execution it got, whose output is
// read from the start, and no other process is created. A resume the CLI
// refused is resume_failed there, never a fresh start.
func TestRecoveryContinuesAHalfFinishedClaudeStart(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume refused %v", refused), func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			if refused {
				m, err := h.send("k1", Primary, "opens the session")
				if err != nil {
					t.Fatal(err)
				}
				h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.claudeSessions = map[string]bool{} })
			}
			accepted := h.crashAfterAcceptedStart()
			h.restart()
			if refused {
				h.eventually("resume failed", func() bool {
					view := h.snapshot().View(Primary)
					return view.State == AgentUnavailable && view.StateReason == "resume_failed"
				})
			} else {
				h.waitAgents(AgentReady, AgentReady)
				if h.executionOf(Primary) != accepted || h.ended(accepted) {
					t.Fatalf("primary runs %s, want the continued %s (ended %v)", h.executionOf(Primary), accepted, h.ended(accepted))
				}
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			if len(h.executions.order) != 3 {
				t.Fatalf("executions %v: the continued start created another", h.executions.order)
			}
		})
	}
}

func TestRecoveryRetiresTheExecutionOfAHalfFinishedStart(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	accepted := h.crashAfterAcceptedStart()
	h.restart()
	h.waitAgents(AgentReady, AgentReady)
	if current := h.executionOf(Primary); current == accepted || !h.ended(accepted) {
		t.Fatalf("primary runs %s; the accepted %s must be canceled, ended=%v", current, accepted, h.ended(accepted))
	}
}

// Nothing of a participant starts beside a process it still
// owns. The execution a half-finished start got accepted is retired; until
// its cancel is accepted and it has ended, the restart waits.
func TestRecoveryStartsNothingBesideAHalfFinishedStartUntilItEnded(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	accepted := h.crashAfterAcceptedStart()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failCancels = 1 })
	h.restart()
	h.eventually("retired", func() bool { return len(h.stored().View(Primary).Retiring) == 1 })
	executions := len(h.executions.order)
	time.Sleep(50 * time.Millisecond)
	if h.ended(accepted) || len(h.executions.order) != executions || h.snapshot().View(Primary).State != AgentRestarting {
		t.Fatalf("a process started beside the retired %s (ended=%v): executions %d→%d, primary %s", accepted, h.ended(accepted),
			executions, len(h.executions.order), h.snapshot().View(Primary).State)
	}
	// The cancel is retried; once the retired process ended, the restart runs.
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.waitAgents(AgentReady, AgentReady)
	if !h.ended(accepted) || len(h.stored().View(Primary).Retiring) != 0 || h.executionOf(Primary) == accepted {
		t.Fatalf("after the retired process ended: ended=%v retiring %v, primary runs %s", h.ended(accepted), h.stored().View(Primary).Retiring, h.executionOf(Primary))
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if !h.ended(accepted) {
		t.Fatal("Stop must cancel the retired execution too")
	}
}

// More requests than the decision bound wait behind one unfinished stdout
// line: the cursor stays before all of them, so a replay after a restart
// reaches every one and must find each decision it already took.
func TestPeerDecisionsBehindAPartialLineSurviveARestart(t *testing.T) {
	// Each of the 65 requests is several full-document saves: the bubble
	// clock bounds the waits, so a loaded runner cannot expire them while
	// the runner is still saving.
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, "claude", "codex")
		primaryID := h.executionOf(Primary)
		h.executions.push(primaryID, "stdout", `{"type":"system",`)
		requests := maxPeerOutcomes + 1
		// In waves inside the recipient's inbox bound: each is delivered first.
		const wave = messagesPerMinute
		for start := 0; start < requests; start += wave {
			for i := start; i < min(start+wave, requests); i++ {
				h.executions.sendToPeer(primaryID, fmt.Sprintf("req-%d", i), fmt.Sprintf("message %d", i))
			}
			delivered := min(start+wave, maxPeerOutcomes)
			h.eventually(fmt.Sprintf("%d delivered", delivered), func() bool { return len(h.eventsOf(EventMessageDelivered)) == delivered })
			h.clock.Add(peerRateWindow + time.Second)
		}
		h.eventually("every request answered", func() bool { return len(h.executions.process(primaryID).replies) == requests })
		h.eventually("decisions saved", func() bool { return len(h.stored().View(Primary).PeerOutcomes) == maxPeerOutcomes })
		// The refusal beyond the bound is answered at once (it is not
		// remembered); its event is stored by the save that follows.
		h.eventually("refusal stored", func() bool { return len(h.eventsOf(EventMessageRefused)) > 0 })
		before, refused := len(h.eventsOf(EventMessage)), h.eventsOf(EventMessageRefused)
		h.restart()
		// The line ends, the cursor passes the requests, and a new one is a
		// barrier that the replay is done.
		h.executions.push(primaryID, "stdout", `"subtype":"init"}`+"\n")
		h.executions.sendToPeer(primaryID, "req-after", "after")
		h.eventually("barrier accepted", func() bool {
			messages := h.eventsOf(EventMessage)
			return len(messages) > 0 && messages[len(messages)-1].Data["text"] == "after"
		})
		if messages := h.eventsOf(EventMessage); len(messages) != before+1 {
			t.Fatalf("message events: %d before the restart, %d after replay and one new request: a decision was applied twice", before, len(messages))
		}
		// The bound refuses the request beyond it rather than forgetting one.
		if before != maxPeerOutcomes || len(refused) != 1 || refused[0].Data["code"] != "peer_backlog" {
			t.Fatalf("before restart: %d messages and refusals %v, want %d and one peer_backlog", before, refused, maxPeerOutcomes)
		}
	})
}

// The store refuses the state that records an accepted request, then the
// Manager restarts: nothing may have answered or delivered the decision the
// store never confirmed, so the replay decides it once more and the
// recipient receives it once.
func TestPeerDecisionIsSavedBeforeItIsAnsweredOrDelivered(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID, peerID := h.executionOf(Primary), h.executionOf(Peer)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool { return len(p.Inbox) > 0 }
	})
	h.executions.sendToPeer(primaryID, "req-1", "first")
	h.eventually("decision taken", func() bool {
		decided := false
		h.onRunner(func(r *runner) { decided = len(r.conv.Inbox) == 1 })
		return decided
	})
	if replies := h.executions.process(primaryID).replies; len(replies) != 0 || h.delivered(peerID, "first") != 0 {
		t.Fatalf("an unsaved decision was answered (%+v) or delivered", replies)
	}
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.executions.sendToPeer(primaryID, "req-2", "second")
	h.eventually("both delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) >= 2 })
	if delivered := h.delivered(peerID, "first"); delivered != 1 || len(h.eventsOf(EventMessage)) != 2 {
		t.Fatalf("first delivered %d times, want once:\n%s", delivered, h.describeEvents())
	}
	h.requireRepliesNameStoredMessages(primaryID)
}

// The state that records an accepted request is stored, its event is not:
// the decision is durable, so it is answered and delivered, and its event
// stays in the stored outbox until it is stored, across a restart too.
func TestPeerDecisionEventIsStoredFromTheOutbox(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID, peerID := h.executionOf(Primary), h.executionOf(Peer)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failEvent = func(e Event) bool { return e.Type == EventMessage }
	})
	h.executions.sendToPeer(primaryID, "req-1", "first")
	h.eventually("delivered", func() bool { return h.delivered(peerID, "first") == 1 })
	outbox := h.stored().Outbox
	if len(outbox) == 0 || outbox[0].Type != EventMessage || outbox[0].Data["text"] != "first" {
		t.Fatalf("stored outbox %+v, want the unstored message event first", outbox)
	}
	h.requireDenseEvents()
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.restart()
	h.executions.sendToPeer(primaryID, "req-2", "second")
	h.eventually("both delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) >= 2 })
	if delivered := h.delivered(peerID, "first"); delivered != 1 || len(h.eventsOf(EventMessage)) != 2 {
		t.Fatalf("first delivered %d times, want once:\n%s", delivered, h.describeEvents())
	}
	h.requireDenseEvents()
	h.requireRepliesNameStoredMessages(primaryID)
}

// delivered counts the inputs of execution id that carry text.
func (h *harness) delivered(id, text string) int {
	count := 0
	for _, input := range h.executions.process(id).inputs {
		if strings.Contains(string(input), `\n`+text+`"`) { // the delivered text, JSON-encoded
			count++
		}
	}
	return count
}

// requireRepliesNameStoredMessages checks that every answer to a request of
// execution id accepted a message the store holds.
func (h *harness) requireRepliesNameStoredMessages(id string) {
	h.t.Helper()
	stored := map[any]bool{}
	for _, message := range h.eventsOf(EventMessage) {
		stored[message.Data["message_id"]] = true
	}
	for _, reply := range h.executions.process(id).replies {
		if !reply.OK || !stored[reply.MessageID] {
			h.t.Fatalf("reply %+v names no stored message:\n%s", reply, h.describeEvents())
		}
	}
}
