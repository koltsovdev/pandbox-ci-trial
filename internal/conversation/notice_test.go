package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// claudeInputs returns the texts written to a Claude process's stdin.
func claudeInputs(t *testing.T, p fakeProcess) []string {
	t.Helper()
	var texts []string
	for _, raw := range p.inputs {
		var message claudeUserMessage
		if err := json.Unmarshal(raw, &message); err == nil && len(message.Message.Content) == 1 {
			texts = append(texts, message.Message.Content[0].Text)
		}
	}
	return texts
}

func noticesTo(texts []string) []string {
	var notices []string
	for _, text := range texts {
		if strings.HasPrefix(text, systemNoticeLabel+"\n") {
			notices = append(notices, text)
		}
	}
	return notices
}

// When the partner becomes unavailable, the other agent learns it
// at once from a system notice instead of waiting for an answer.
func TestPartnerUnavailableReachesTheOtherAgent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	for attempt := 0; attempt <= restartBudget; attempt++ {
		id := h.executionOf(Peer)
		h.executions.end(id, 1)
		h.eventually("restart", func() bool {
			p := h.snapshot()
			return p.View(Peer).ExecutionID != id || p.View(Peer).State == AgentUnavailable
		})
		if attempt < restartBudget {
			h.waitAgents(AgentReady, AgentReady)
		}
	}
	h.waitAgents(AgentReady, AgentUnavailable)
	h.eventually("notice delivered", func() bool {
		return len(noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))) == 1
	})
	notice := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))[0]
	if !strings.Contains(notice, "Codex is unavailable (restart budget exhausted)") || !strings.Contains(notice, "Continue on your own.") {
		t.Fatalf("notice = %q", notice)
	}
	events := h.eventsOf(EventAgentNotice)
	if len(events) != 1 || events[0].Role != Primary || events[0].Data["reason"] != noticePartnerUnavailable {
		t.Fatalf("notice events = %+v", events)
	}
	// A notice is not user input: Claude must not see it as a human message.
	for _, raw := range h.executions.process(h.executionOf(Primary)).inputs {
		if strings.Contains(string(raw), systemNoticeLabel) && strings.Contains(string(raw), `"origin"`) {
			t.Fatalf("notice marked as human input: %s", raw)
		}
	}
}

// An accepted partner message that definitely fails is reported
// to its sender; a failed user message is not, and notices never chain.
func TestDroppedPartnerMessageReachesItsSender(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.attached(Peer)
	// The peer's app-server refuses every turn with an error V1 does not
	// read as definite: each message fails, nothing is retried.
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.refuse = map[string]map[string]any{"turn/start": {"code": -32603, "message": "model unavailable"}}
	})
	h.onRunner(func(r *runner) {
		id := acceptMessage(r, Peer, "from the primary")
		r.entry(id).From = Primary
		acceptMessage(r, Peer, "from the user")
		r.save()
		r.pump(Peer)
	})
	h.eventually("both dropped", func() bool { return len(h.eventsOf(EventMessageDropped)) == 2 })
	h.eventually("sender told", func() bool {
		return len(noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))) == 1
	})
	notice := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))[0]
	if !strings.Contains(notice, "Your last message to Codex was not delivered (delivery failed)") || !strings.Contains(notice, "Continue on your own.") {
		t.Fatalf("notice = %q", notice)
	}
	h.waitAgents(AgentReady, AgentReady)
	if events := h.eventsOf(EventAgentNotice); len(events) != 1 || events[0].Data["reason"] != noticeMessageDropped {
		t.Fatalf("notice events = %+v", events)
	}
}

// An idle agent waits for nothing: a notice must not wake it up.
func TestNoticeDoesNotWakeAnIdleAgent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	idle := h.executionOf(Primary)
	h.onRunner(func(r *runner) { r.endAgent(Primary, AgentIdle, "inactivity") })
	h.eventually("idle", func() bool { return h.stored().View(Primary).State == AgentIdle })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	if events := h.eventsOf(EventAgentNotice); len(events) != 0 || h.snapshot().View(Primary).State != AgentIdle || h.executionOf(Primary) != idle {
		t.Fatalf("idle primary was notified: %+v", events)
	}
	if _, err := h.send(freshKey(), Primary, "resume"); err != nil {
		t.Fatal(err)
	}
}

// A notice owed to an agent whose start queue is full is kept and handed
// over once the agent accepts input; agent.notice.delivered confirms it.
func TestNoticeWaitsForAFullStartQueue(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.onRunner(func(r *runner) {
		r.conv.Participant(Primary).State = AgentStarting
		for range messageQueueLimit {
			acceptMessage(r, Primary, "user task")
		}
		r.setAgentState(Peer, AgentUnavailable, "start_failed")
	})
	if inputs := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary)))); len(inputs) != 0 {
		t.Fatalf("a starting agent got input: %q", inputs)
	}
	h.onRunner(func(r *runner) { r.becomeReady(Primary, "pair_started") })
	h.eventually("notice and queued messages confirmed", func() bool {
		return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 && len(h.eventsOf(EventMessageDelivered)) == messageQueueLimit
	})
	texts := claudeInputs(t, h.executions.process(h.executionOf(Primary)))
	if len(texts) != messageQueueLimit+1 || texts[0] != "user task" || len(noticesTo(texts)) != 1 {
		t.Fatalf("inputs = %q", texts)
	}
}

// A notice whose write failed is handed to the next process generation.
func TestNoticeSurvivesAFailedWriteAndARestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	first := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	if events := h.eventsOf(EventAgentNotice); len(events) != 1 || len(claudeInputs(t, h.executions.process(first))) != 0 {
		t.Fatalf("notice = %+v, inputs = %d", events, len(claudeInputs(t, h.executions.process(first))))
	}
	h.executions.end(first, 1)
	h.eventually("restarted", func() bool { return h.executionOf(Primary) != first && h.snapshot().View(Primary).State == AgentReady })
	h.eventually("notice confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	if notices := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary)))); len(notices) != 1 || !strings.Contains(notices[0], "unavailable") {
		t.Fatalf("notices after restart = %q", notices)
	}
}

// The pair instructions name the notice label without giving every notice
// the meaning "your partner cannot answer": a messaging_resumed notice says
// the opposite, and both must read as instructed.
func TestPairInstructionsLetEachNoticeSayWhatToDo(t *testing.T) {
	for _, role := range []Role{Primary, Peer} {
		rules := pairInstructions(role, "claude", "codex")
		line := ""
		for _, candidate := range strings.Split(rules, "\n") {
			if strings.Contains(candidate, systemNoticeLabel) {
				line = candidate
			}
		}
		if line == "" || !strings.Contains(line, "continue on your own") || !strings.Contains(line, "messaging works again") || strings.Contains(line, ": it tells you that your partner cannot answer") {
			t.Fatalf("%s notice rule = %q", role, line)
		}
	}
}

// A notice whose input the provider definitely refused is retried by the
// same live process, from housekeeping, without waiting for a restart.
func TestRefusedNoticeIsRetriedByTheSameProcess(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	if inputs := claudeInputs(t, h.executions.process(primary)); len(inputs) != 0 {
		t.Fatalf("inputs = %q", inputs)
	}
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("notice confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	if h.executionOf(Primary) != primary || len(noticesTo(claudeInputs(t, h.executions.process(primary)))) != 1 {
		t.Fatalf("notice retried by %s, inputs %q", h.executionOf(Primary), claudeInputs(t, h.executions.process(primary)))
	}
}

// An owed notice survives a Manager restart: the recovered Manager hands it
// to the reattached process.
func TestOwedNoticeSurvivesAManagerRestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed"); _ = r.save() })
	if owed := h.stored().View(Primary).Notices; len(owed) != 1 || owed[0].SentTo != 0 {
		t.Fatalf("stored notices = %+v", owed)
	}
	h.restart()
	h.eventually("notice confirmed after restart", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	if h.executionOf(Primary) != primary || len(noticesTo(claudeInputs(t, h.executions.process(primary)))) != 1 {
		t.Fatalf("inputs after restart = %q", claudeInputs(t, h.executions.process(primary)))
	}
	h.eventually("obligation closed", func() bool { return len(h.stored().View(Primary).Notices) == 0 })
}

// A write whose runtime reply was lost may have reached the process: the
// notice is not written to the same process again.
func TestNoticeIsNotResentAfterALostAcknowledgement(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	for range 3 {
		h.onRunner(func(r *runner) { r.housekeeping() })
	}
	if notices := noticesTo(claudeInputs(t, h.executions.process(primary))); len(notices) != 1 {
		t.Fatalf("the notice was written %d times to the same process", len(notices))
	}
	if owed := h.snapshot().View(Primary).Notices; len(owed) != 1 || owed[0].Retries != 0 {
		t.Fatalf("an ambiguous write must keep the notice owed without a retry: %+v", owed)
	}
}

// Notices an agent no longer waits for are retired in storage with its state
// change, so a Manager restart and a later resume do not deliver them.
func TestRetiredNoticeStaysRetiredAcrossAManagerRestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	h.onRunner(func(r *runner) { r.setAgentState(Primary, AgentUnavailable, "start_failed") })
	if owed := h.stored().View(Primary).Notices; len(owed) != 0 {
		t.Fatalf("retired notices are still stored: %+v", owed)
	}
	h.restart()
	if _, err := h.send(freshKey(), Primary, "resume"); err != nil {
		t.Fatal(err)
	}
	h.eventually("primary resumed", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.eventually("user input delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	if notices := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary)))); len(notices) != 0 {
		t.Fatalf("a retired notice was delivered after the restart: %q", notices)
	}
}

// failSavesAfter lets the first save that satisfies committed through and
// fails every later save that satisfies it, as a store failing right after a
// transition was committed.
func (h *harness) failSavesAfter(committed func(Conversation) bool) {
	once := false
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			if !committed(p) {
				return false
			}
			if !once {
				once = true
				return false
			}
			return true
		}
	})
}

// The partner_unavailable notice is saved in the same snapshot as
// the unavailable state, so a store failure right after that save and a
// Manager restart do not lose it.
func TestPartnerUnavailableNoticeIsSavedWithTheState(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.failSavesAfter(func(p Conversation) bool { return p.View(Peer).State == AgentUnavailable })
	h.onRunner(func(r *runner) { r.setAgentState(Peer, AgentUnavailable, "start_failed") })
	if owed := h.stored().View(Primary).Notices; h.stored().View(Peer).State != AgentUnavailable || len(owed) != 1 || owed[0].Reason != noticePartnerUnavailable {
		t.Fatalf("stored peer %s with primary notices %+v", h.stored().View(Peer).State, owed)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.eventually("notice confirmed after restart", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) >= 1 })
}

// The messaging_resumed notices are saved with the cleared pause
// flag, so a store failure right after it and another Manager restart still
// hand them over.
func TestMessagingResumedNoticesAreSavedWithTheClearedPause(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.onRunner(func(r *runner) { r.conv.LegacyPaused = true; _ = r.save() })
	h.failSavesAfter(func(p Conversation) bool { return !p.LegacyPaused })
	h.restart()
	h.eventually("pause cleared in storage", func() bool { return !h.stored().LegacyPaused })
	stored := h.stored()
	if len(stored.View(Primary).Notices) != 1 || len(stored.View(Peer).Notices) != 1 || stored.View(Primary).Notices[0].Reason != noticeMessagingResumed {
		t.Fatalf("stored notices primary %+v peer %+v", stored.View(Primary).Notices, stored.View(Peer).Notices)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.eventually("both notices confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) >= 2 })
}

// A Codex notice the previous Manager wrote is confirmed by its answer read
// after a restart: the request it went with is saved with it, so it is not
// sent again and does not stay open.
func TestCodexNoticeWrittenBeforeARestartIsConfirmedByItsAnswer(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.attached(Peer)
	peerID := h.executionOf(Peer)
	// The answer stays unread: the stream waits to reconnect.
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[1].Stream
		return s != nil && s.State == StreamReconnecting
	})
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Peer)
	})
	h.eventually("written", func() bool { return h.inputsWith(peerID, `"notice-1"`) == 1 })
	if open := h.stored().View(Peer).Notices; len(open) != 1 || open[0].SentRPC == 0 || open[0].SentMethod != "turn/start" {
		t.Fatalf("stored notice = %+v", open)
	}
	h.service.Close()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = nil })
	close(detach)
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.eventually("confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	if h.inputsWith(peerID, `"notice-1"`) != 1 || len(h.stored().View(Peer).Notices) != 0 {
		t.Fatalf("notice sent %d times, open %+v", h.inputsWith(peerID, `"notice-1"`), h.stored().View(Peer).Notices)
	}
}

// A notice refused by the provider is read like a message: a refusal moves
// where the next input goes, never the turn V1 observed. A mismatch steers
// the notice into the turn it names; a turn that takes no input makes it
// wait; the next turn/started then ends the open turn and opens the new one.
func TestCodexNoticeRefusalsDoNotChangeTheObservedTurn(t *testing.T) {
	compact, _ := protocolRefusals(t, "codex-compact")
	for _, c := range []struct {
		name string
		// provider is what the app-server does when the notice arrives.
		provider func(f *fakeExecutions, p *fakeProcess)
		steers   []string // the expected turns of the notice's steers
	}{
		{"another turn runs", func(_ *fakeExecutions, p *fakeProcess) { p.turn = "turn-B" }, []string{"turn-1", "turn-B"}},
		{"a compaction runs", func(f *fakeExecutions, _ *fakeProcess) {
			f.refuse = map[string]map[string]any{"turn/steer": {"code": compact[1].Code, "message": compact[1].Message, "data": compact[1].Data}}
		}, []string{"turn-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			peerID := h.executionOf(Peer)
			h.executions.mu.Lock()
			h.executions.processes[peerID].hold = true
			h.executions.mu.Unlock()
			h.executions.sendToPeer(h.executionOf(Primary), "req-1", "start a turn")
			h.eventually("turn-1 running", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
			h.executions.mu.Lock()
			c.provider(h.executions, h.executions.processes[peerID])
			h.executions.mu.Unlock()
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Peer)
				a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
				r.sendNotices(Peer)
			})
			h.eventually("refusals answered", func() bool {
				steers := 0
				for _, input := range inputsWithMethod(t, h.executions.process(peerID), "turn/steer") {
					if strings.Contains(fmt.Sprint(input), "notice-1") {
						steers++
					}
				}
				return steers == len(c.steers)
			})
			var targets []string
			for _, input := range inputsWithMethod(t, h.executions.process(peerID), "turn/steer") {
				if strings.Contains(fmt.Sprint(input), "notice-1") {
					targets = append(targets, input["params"].(map[string]any)["expectedTurnId"].(string))
				}
			}
			if !slices.Equal(targets, c.steers) {
				t.Fatalf("notice steers into %v, want %v", targets, c.steers)
			}
			// Its last answer applied: delivered, or waiting without a spent retry.
			h.eventually("notice settled", func() bool {
				settled := false
				h.onRunner(func(r *runner) {
					open := r.conv.Participant(Peer).openNotice("notice-1")
					settled = open == nil || (open.SentTo == 0 && open.Retries == 0 && r.live[Peer.index()].inputBlocked != "")
				})
				return settled
			})
			if a := h.snapshot().View(Peer); a.State != AgentWorking || a.TurnID != "turn-1" {
				t.Fatalf("observed turn after the notice: %s %q", a.State, a.TurnID)
			}
			h.executions.push(peerID, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-B"}}}`+"\n")
			h.eventually("turn-B opened", func() bool { return h.snapshot().View(Peer).TurnID == "turn-B" })
			var peerTurns []Event
			for _, e := range h.eventsOf(EventAgentTurn) {
				if e.Role == Peer {
					peerTurns = append(peerTurns, e)
				}
			}
			closed, opened := peerTurns[len(peerTurns)-2], peerTurns[len(peerTurns)-1]
			if closed.TurnID != "turn-1" || closed.Data["reason"] != "end_not_observed" || opened.TurnID != "turn-B" || opened.Data["phase"] != "started" {
				t.Fatalf("turns: %+v then %+v", closed, opened)
			}
		})
	}
}

// Each Codex notice is marked handed over in the save that reserves its own
// request: a Manager that ends after the first notice's save leaves the
// second one due, so the next Manager sends it, and each notice is written
// and confirmed exactly once.
func TestCodexNoticesAreHandedOverEachWithItsRequest(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.attached(Peer)
	peerID := h.executionOf(Peer)
	h.failSavesAfter(func(p Conversation) bool {
		open := p.View(Peer).Notices
		return len(open) > 0 && open[0].SentRPC != 0
	})
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "first notice"},
			OpenNotice{ID: "notice-2", Reason: noticeMessagingResumed, Text: "second notice"})
		r.sendNotices(Peer)
	})
	h.eventually("first written", func() bool { return h.inputsWith(peerID, `"notice-1"`) == 1 })
	if open := h.stored().View(Peer).Notices; len(open) != 2 || open[1].SentTo != 0 || open[1].SentRPC != 0 {
		t.Fatalf("stored notices %+v: the second is marked without its request", open)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.eventually("both confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 2 })
	if h.inputsWith(peerID, `"notice-1"`) != 1 || h.inputsWith(peerID, `"notice-2"`) != 1 || len(h.stored().View(Peer).Notices) != 0 {
		t.Fatalf("written %d and %d times, open %+v", h.inputsWith(peerID, `"notice-1"`), h.inputsWith(peerID, `"notice-2"`), h.stored().View(Peer).Notices)
	}
}

// A notice is handed to one process once: handing notices over twice in one
// transition (before the first request is reserved) writes it once.
func TestCodexNoticeIsHandedToAProcessOnce(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.attached(Peer)
	peerID := h.executionOf(Peer)
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.batch(func() {
			r.sendNotices(Peer)
			r.sendNotices(Peer)
		})
	})
	h.eventually("confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	h.onRunner(func(r *runner) { r.housekeeping() })
	if written := h.inputsWith(peerID, `"notice-1"`); written != 1 {
		t.Fatalf("notice written %d times", written)
	}
}

// A notice's steer refused after a Manager restart is read with the turn it
// expected: a mismatch sends it into the turn the refusal names at once,
// without spending a notice retry.
func TestCodexNoticeRefusedAfterARestartKeepsItsTarget(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	peerID := h.executionOf(Peer)
	h.executions.mu.Lock()
	h.executions.processes[peerID].hold = true
	h.executions.mu.Unlock()
	h.executions.sendToPeer(h.executionOf(Primary), "req-1", "start a turn")
	h.eventually("turn-1 running", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
	// The provider moved on to turn-B, and the refusal stays unread.
	h.executions.mu.Lock()
	h.executions.processes[peerID].turn = "turn-B"
	h.executions.mu.Unlock()
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[1].Stream
		return s != nil && s.State == StreamReconnecting
	})
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Peer)
	})
	h.eventually("steer written", func() bool { return h.inputsWith(peerID, `"notice-1"`) == 1 })
	if open := h.stored().View(Peer).Notices; len(open) != 1 || open[0].SentTarget != "turn-1" {
		t.Fatalf("stored notice %+v", open)
	}
	h.service.Close()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = nil })
	close(detach)
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.eventually("confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	var targets []string
	for _, input := range inputsWithMethod(t, h.executions.process(peerID), "turn/steer") {
		if strings.Contains(fmt.Sprint(input), "notice-1") {
			targets = append(targets, input["params"].(map[string]any)["expectedTurnId"].(string))
		}
	}
	if !slices.Equal(targets, []string{"turn-1", "turn-B"}) {
		t.Fatalf("notice steers into %v", targets)
	}
}

// The memory mark that keeps one process from getting a Codex notice twice
// holds a notice only until its request is reserved: many notices confirmed
// by one process leave it empty.
func TestCodexNoticeMarksDoNotGrowWithTheProcess(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.attached(Peer)
	const notices = 40
	for i := range notices {
		h.onRunner(func(r *runner) {
			a := r.conv.Participant(Peer)
			a.Notices = append(a.Notices, OpenNotice{ID: fmt.Sprintf("notice-%d", i), Reason: noticeMessagingResumed, Text: "notice text"})
			r.sendNotices(Peer)
		})
		h.eventually(fmt.Sprintf("notice %d confirmed", i), func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == i+1 })
	}
	h.onRunner(func(r *runner) {
		if handed := len(r.live[Peer.index()].noticesHanded); handed != 0 || len(r.conv.Participant(Peer).Notices) != 0 {
			t.Fatalf("after %d confirmed notices: %d marks, %d open", notices, handed, len(r.conv.Participant(Peer).Notices))
		}
	})
}
