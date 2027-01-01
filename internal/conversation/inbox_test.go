package conversation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var freshKeys atomic.Int64

// freshKey is an idempotency key no other message of the test run has, so
// a send with it is always a new message.
func freshKey() string { return fmt.Sprintf("fresh-%d", freshKeys.Add(1)) }

func (h *harness) send(key string, to Role, text string) (Message, error) {
	h.t.Helper()
	return h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: key, To: to, Text: text})
}

func (h *harness) message(id string) Message {
	h.t.Helper()
	m, err := h.service.Message(context.Background(), "owner", h.pair.ID, id)
	if err != nil {
		h.t.Fatalf("message %s: %v", id, err)
	}
	return m
}

// holdCodexStarts keeps a Codex participant's turn/start unanswered: the
// first message stays sending and the next ones accepted.
func (h *harness) holdCodexStarts() {
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/start": true} })
}

// A key answers the message it made in every state, also after the
// conversation ended and its outcome was archived; the same key with
// another request is a conflict, and a message without a key is refused.
func TestMessageKeyAnswersItsMessageInEveryState(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	if _, err := h.send("", Primary, "first"); !errors.Is(err, ErrInvalidInput) || len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatalf("send without a key = %v", err)
	}
	first, err := h.send("k1", Primary, "first")
	if err != nil || first.State != MessageAccepted || first.Text != "first" || first.Revision != 1 {
		t.Fatalf("send = %+v, %v", first, err)
	}
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	again, err := h.send("k1", Primary, "first")
	if err != nil || again.ID != first.ID || again.State != MessageSending || again.Text != "first" {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	if _, err := h.send("k1", Primary, "other"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("same key, other text = %v", err)
	}
	if inputs := h.eventsOf(EventUserInput); len(inputs) != 1 {
		t.Fatalf("user.input events %d: a repeat was accepted again", len(inputs))
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("archived", func() bool { return h.runner() == nil })
	if stored := h.stored(); len(stored.Inbox) != 0 || len(stored.Finished) != 0 || !stored.Settled() {
		t.Fatalf("after the stop: inbox %+v finished %+v settled %v", stored.Inbox, stored.Finished, stored.Settled())
	}
	// It may have reached the process that the stop ended: unknown.
	ended, err := h.send("k1", Primary, "first")
	if err != nil || ended.ID != first.ID || ended.State != MessageUnknown || ended.Text != "first" || ended.StateReason == nil || *ended.StateReason != "process_stopped" {
		t.Fatalf("repeat after the stop = %+v, %v", ended, err)
	}
	if _, err := h.send("k1", Primary, "other"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("same key, other text after the stop = %v", err)
	}
	if _, err := h.send("k2", Primary, "new"); !errors.Is(err, ErrStopped) {
		t.Fatalf("new key after the stop = %v", err)
	}
}

// An accepted message can be edited and canceled; one that is sending or
// finished cannot, and the refusal carries the message as stored, with its
// content, so its state tells what happened.
func TestEditAndCancelChangeOnlyAnAcceptedMessage(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first, _ := h.send("k1", Primary, "first")
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	second, err := h.send("k2", Primary, "second")
	if err != nil || second.State != MessageAccepted {
		t.Fatalf("second = %+v, %v", second, err)
	}
	// The snapshot lists both, in order, and the participant is busy.
	view := h.snapshot().Snapshot().Participants[0]
	if len(view.Inbox) != 2 || view.Inbox[0].ID != first.ID || view.Inbox[0].State != MessageSending || view.Inbox[1].ID != second.ID ||
		view.Inbox[1].State != MessageAccepted || !slices.Contains(view.Busy, BusyInput) {
		t.Fatalf("snapshot inbox %+v busy %v", view.Inbox, view.Busy)
	}
	edited, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: second.ID, Text: "second, edited", ExpectedRevision: 1})
	if err != nil || edited.Revision != 2 || edited.Text != "second, edited" || edited.State != MessageAccepted {
		t.Fatalf("edit = %+v, %v", edited, err)
	}
	stale, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: second.ID, Text: "lost", ExpectedRevision: 1})
	if !errors.Is(err, ErrRevisionConflict) || stale.ID != second.ID || stale.Revision != 2 || stale.Text != "second, edited" {
		t.Fatalf("stale edit = %+v, %v", stale, err)
	}
	sending, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, first.ID)
	if !errors.Is(err, ErrMessageNotPending) || sending.State != MessageSending || sending.Text != "first" {
		t.Fatalf("cancel of a sending message = %+v, %v", sending, err)
	}
	if _, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: first.ID, Text: "late", ExpectedRevision: 1}); !errors.Is(err, ErrMessageNotPending) {
		t.Fatalf("edit of a sending message = %v", err)
	}
	canceled, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, second.ID)
	if err != nil || canceled.State != MessageCanceled || canceled.Text != "second, edited" {
		t.Fatalf("cancel = %+v, %v", canceled, err)
	}
	again, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, second.ID)
	if !errors.Is(err, ErrMessageNotPending) || again.State != MessageCanceled || again.Text != "second, edited" {
		t.Fatalf("second cancel = %+v, %v", again, err)
	}
	if _, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, "no-such-message"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel of an unknown message = %v", err)
	}
	if view := h.snapshot().Snapshot().Participants[0]; len(view.Inbox) != 1 || view.Inbox[0].ID != first.ID {
		t.Fatalf("snapshot inbox after the cancel %+v", view.Inbox)
	}
	dropped := h.eventsOf(EventMessageDropped)
	if len(dropped) != 1 || dropped[0].Data["message_id"] != second.ID || dropped[0].Data["reason"] != "canceled" || len(h.eventsOf(EventMessageEdited)) != 1 {
		t.Fatalf("dropped %+v, edited %d", dropped, len(h.eventsOf(EventMessageEdited)))
	}
}

// The edited content is what the process gets, and what the message
// answers after a Manager restart and after its outcome was archived.
func TestEditedContentIsSentAndSurvivesRestartAndArchive(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	execution := h.executionOf(Primary)
	first, _ := h.send("k1", Primary, "first")
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	second, _ := h.send("k2", Primary, "draft")
	if _, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: second.ID, Text: "final", ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if m := h.message(second.ID); m.Text != "final" || m.Revision != 2 || m.State != MessageAccepted {
		t.Fatalf("after the restart = %+v", m)
	}
	// The first message's start is answered: the second one is sent next.
	rpc := h.stored().Inbox[0].Send.RPCID
	h.executions.push(execution, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-9"}}}`+"\n", rpc))
	// (Steered into turn-9 first, which the fake app-server no longer runs,
	// then started: written twice, both times edited.)
	h.eventually("second started", func() bool {
		entry := storedEntry(h.stored(), second.ID)
		return entry != nil && entry.State == MessageSending && entry.Send.Method == "turn/start"
	})
	if h.inputsWith(execution, `"final"`) == 0 || h.inputsWith(execution, `"draft"`) != 0 {
		t.Fatalf("inputs: %d with the edited text, %d with the draft", h.inputsWith(execution, `"final"`), h.inputsWith(execution, `"draft"`))
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("archived", func() bool { return h.runner() == nil })
	if m := h.message(second.ID); m.Text != "final" || m.State != MessageUnknown {
		t.Fatalf("archived = %+v", m)
	}
	if m := h.message(first.ID); m.State != MessageDelivered || m.TurnID == nil || *m.TurnID != "turn-9" || m.Text != "first" {
		t.Fatalf("archived first = %+v", m)
	}
}

// A command whose state write failed is never answered as accepted, not
// even by a repeat while the store fails: memory that is not stored does
// not answer. Once a write succeeds the message exists exactly once.
func TestUnstoredAdmissionIsNeverAnswered(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	if _, err := h.send("k1", Primary, "hello"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("send whose write failed = %v", err)
	}
	if _, err := h.send("k1", Primary, "hello"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("repeat while writes fail = %v", err)
	}
	if len(h.eventsOf(EventUserInput)) != 0 || len(h.stored().Inbox) != 0 {
		t.Fatal("an unstored admission was stored")
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	m, err := h.send("k1", Primary, "hello")
	if err != nil || m.Text != "hello" {
		t.Fatalf("repeat once writes work = %+v, %v", m, err)
	}
	// The save that stored it hands it over, before any housekeeping tick.
	h.within(housekeepingPeriod/2, "delivered", func() bool {
		delivered := 0
		for _, event := range h.eventsNow() {
			if event.Type == EventMessageDelivered {
				delivered++
			}
		}
		return delivered == 1
	})
	if inputs := h.eventsOf(EventUserInput); len(inputs) != 1 || inputs[0].Data["message_id"] != m.ID || h.stored().MessageSeq != 1 {
		t.Fatalf("user.input %+v, message seq %d", inputs, h.stored().MessageSeq)
	}
}

// A participant takes at most inboxMessages unconfirmed messages, and a
// message must fit one live input once encoded.
func TestInboxBoundsRefuseBeforeAcceptance(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	for i := range inboxMessages {
		if _, err := h.send(fmt.Sprintf("k%d", i), Primary, fmt.Sprintf("message %d", i)); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	if _, err := h.send("over", Primary, "one more"); !errors.Is(err, ErrInboxFull) {
		t.Fatalf("message over the bound = %v", err)
	}
	if len(h.eventsOf(EventUserInput)) != inboxMessages {
		t.Fatalf("user.input events %d", len(h.eventsOf(EventUserInput)))
	}
}

// A message over one live input is refused before it is stored.
func TestMessageOverOneLiveInputIsRefused(t *testing.T) {
	h := newSoloHarness(t, "codex")
	// Within the character limit, but 400 000 bytes.
	if _, err := h.send("large", Primary, strings.Repeat("😀", maxUserInputChars)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("message over one live input = %v", err)
	}
	// Just under the limit once encoded is accepted.
	if _, err := h.send("fits", Primary, strings.Repeat("😀", 60000)); err != nil {
		t.Fatalf("message within one live input = %v", err)
	}
	if len(h.eventsOf(EventUserInput)) != 1 {
		t.Fatal("a message over the limit was accepted")
	}
}

// The admission's save is stored and the Manager ends before its wake: the
// accepted message alone is what is owed. After a restart (or on the next
// housekeeping) the idle participant is resumed and the message delivered
// once, without new input.
func TestAcceptedMessageWithoutItsWakeIsDeliveredOnce(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(h *harness)
	}{
		{"manager restart", func(h *harness) { h.restart() }},
		{"housekeeping", func(h *harness) { h.onRunner(func(r *runner) { r.housekeeping() }) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			h.clock.Add(2 * time.Hour)
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
			executions := len(h.executions.order)
			var id string
			h.onRunner(func(r *runner) {
				id = acceptMessage(r, Primary, "owed")
				if err := r.save(); err != nil { // the cut: stored, never woken
					t.Fatal(err)
				}
			})
			c.then(h)
			h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
			if got := h.message(id); got.State != MessageDelivered || len(h.executions.order) != executions+1 {
				t.Fatalf("message %+v, executions %d→%d", got, executions, len(h.executions.order))
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			if h.inputsWith(h.executionOf(Primary), `"owed"`) != 1 || len(h.executions.order) != executions+1 {
				t.Fatalf("delivered %d times, executions %d", h.inputsWith(h.executionOf(Primary), `"owed"`), len(h.executions.order))
			}
		})
	}
}

// A steer refused because the provider runs another turn than the one V1
// saw (its start was lost) goes into the turn the refusal names, read from
// the real refusal text; the observed turn stays until a start or end is
// observed, and then the open one ends unknown and the new one opens.
func TestSteerGoesIntoTheTurnARefusalNamesWithoutChangingTheObservedTurn(t *testing.T) {
	// startUnknown: a start V1 cannot follow happened before (StartUnknown),
	// so answers name no turn; the refusal still moves the dispatch target.
	for _, startUnknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("startUnknown=%v", startUnknown), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			execution := h.executionOf(Primary)
			h.executions.mu.Lock()
			h.executions.processes[execution].hold = true
			h.executions.mu.Unlock()
			if _, err := h.send("k1", Primary, "first"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn-1 running", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
			// The provider moved on to turn-B; V1 did not see its start.
			h.executions.mu.Lock()
			h.executions.processes[execution].turn = "turn-B"
			h.executions.mu.Unlock()
			if startUnknown {
				h.onRunner(func(r *runner) {
					r.startUnknown(Primary)
					r.save()
				})
			}
			second, _ := h.send("k2", Primary, "second")
			h.eventually("second delivered", func() bool { return h.message(second.ID).State == MessageDelivered })
			steers := inputsWithMethod(t, h.executions.process(execution), "turn/steer")
			if len(steers) != 2 || steers[0]["params"].(map[string]any)["expectedTurnId"] != "turn-1" || steers[1]["params"].(map[string]any)["expectedTurnId"] != "turn-B" {
				t.Fatalf("steers = %v", steers)
			}
			if m := h.message(second.ID); m.TurnID == nil || *m.TurnID != "turn-B" {
				t.Fatalf("second = %+v", m)
			}
			if a := h.snapshot().View(Primary); a.State != AgentWorking || a.TurnID != "turn-1" {
				t.Fatalf("observed turn after the refusal: %s %s", a.State, a.TurnID)
			}
			h.executions.push(execution, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-B"}}}`+"\n")
			h.eventually("turn-B opened", func() bool { return h.snapshot().View(Primary).TurnID == "turn-B" })
			turns := h.eventsOf(EventAgentTurn)
			closed := turns[len(turns)-2]
			opened := turns[len(turns)-1]
			if closed.TurnID != "turn-1" || closed.Data["status"] != "unknown" || closed.Data["reason"] != "end_not_observed" || opened.TurnID != "turn-B" || opened.Data["phase"] != "started" {
				t.Fatalf("turn events: %+v then %+v", closed, opened)
			}
		})
	}
}

// A turn that takes no input (a compaction) refuses messages in the exact
// form of the real app-server. The message waits, probed again after a
// growing backoff without spending its delivery budget, and goes once the
// provider takes input, also when the compaction's end was lost in a gap.
// A turn end that is seen lets it go at once.
func TestMessageWaitsForATurnThatTakesNoInput(t *testing.T) {
	compact, _ := protocolRefusals(t, "codex-compact")
	refusal := map[string]any{"code": compact[0].Code, "message": compact[0].Message}
	for _, c := range []struct {
		name string
		end  func(h *harness, execution string)
	}{
		{"its end lost in a gap", func(h *harness, execution string) {
			h.executions.lose(execution, 3)
			h.clock.Add(blockedProbeMax)
			h.onRunner(func(r *runner) { r.housekeeping() })
		}},
		{"its end seen", func(h *harness, execution string) {
			h.executions.push(execution, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"compact-1","status":"completed"}}}`+"\n")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			execution := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.refuse = map[string]map[string]any{"turn/start": refusal}
			})
			m, _ := h.send("k1", Primary, "after the compaction")
			starts := func() int { return len(inputsWithMethod(t, h.executions.process(execution), "turn/start")) }
			h.eventually("refused", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 1 })
			// No tight loop: nothing is sent again before the backoff.
			for range 3 {
				h.onRunner(func(r *runner) { r.housekeeping() })
			}
			if starts() != 1 || h.message(m.ID).State != MessageAccepted {
				t.Fatalf("before the backoff: %d starts, %+v", starts(), h.message(m.ID))
			}
			h.clock.Add(blockedProbeBase + time.Second)
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("probed again", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 2 })
			h.clock.Add(blockedProbeBase + time.Second) // the next wait is longer
			h.onRunner(func(r *runner) { r.housekeeping() })
			if starts() != 2 {
				t.Fatalf("the backoff did not grow: %d starts", starts())
			}
			// A long compaction: more probes than a message's delivery budget.
			for probe := 3; probe <= maxRequeues+3; probe++ {
				h.clock.Add(blockedProbeMax)
				h.onRunner(func(r *runner) { r.housekeeping() })
				h.eventually(fmt.Sprintf("probe %d refused", probe), func() bool { return len(h.eventsOf(EventMessageRequeued)) == probe })
			}
			if got := h.message(m.ID); got.State != MessageAccepted {
				t.Fatalf("after %d probes: %+v", starts(), got)
			}
			// The compaction ends.
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse = nil })
			c.end(h, execution)
			h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
			if dropped := h.eventsOf(EventMessageDropped); len(dropped) != 0 {
				t.Fatalf("dropped = %+v", dropped)
			}
			// Each probe was its own write, the budget untouched.
			h.freshSequences(execution, maxRequeues+4)
		})
	}
}

// Any other refusal of a message's input is definite: the message failed,
// and it is not sent again.
func TestUnrecognizedRefusalFailsTheMessage(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.refuse = map[string]map[string]any{"turn/start": {"code": codexInternalError, "message": "model unavailable; not an ActiveTurnNotSteerable { turn_kind: Compact } case"}}
	})
	m, _ := h.send("k1", Primary, "hello")
	h.eventually("failed", func() bool { return h.message(m.ID).State == MessageFailed })
	h.clock.Add(blockedProbeMax)
	h.onRunner(func(r *runner) { r.housekeeping() })
	if got := h.message(m.ID); got.StateReason == nil || *got.StateReason != "delivery_failed" || len(inputsWithMethod(t, h.executions.process(execution), "turn/start")) != 1 {
		t.Fatalf("message %+v, starts %d", got, len(inputsWithMethod(t, h.executions.process(execution), "turn/start")))
	}
}

// A command answers only from stored state: when the save that confirms
// memory runs a wake whose own save fails (the message became sending in
// memory only), the command is unconfirmed, not "not pending".
func TestCommandAfterAFailedNestedSaveIsUnconfirmed(t *testing.T) {
	h := newSoloHarness(t, "codex")
	writes := 0
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(Conversation) bool {
			writes++
			return writes == 1 || writes == 3 // the admission, then the wake's sending save
		}
	})
	if _, err := h.send("k1", Primary, "hello"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("send = %v", err)
	}
	var id string
	h.onRunner(func(r *runner) { id = r.conv.Inbox[0].ID })
	if m, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, id); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("cancel after the failed nested save = %+v, %v", m, err)
	}
	if stored := h.stored(); len(stored.Inbox) != 1 || stored.Inbox[0].State != MessageAccepted {
		t.Fatalf("stored inbox %+v", stored.Inbox)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.eventually("delivered", func() bool {
		h.onRunner(func(r *runner) { r.housekeeping() })
		return len(h.eventsOf(EventMessageDelivered)) == 1
	})
}

// The size check holds for the largest provider IDs a message can be
// written with: thread and turn IDs at their bound, every byte at its
// largest JSON escape, and the largest request ID. With such IDs a text one
// byte over one live input is refused before it is accepted, and a text
// that fits exactly is accepted.
func TestMessageSizeCountsTheLargestProviderIDs(t *testing.T) {
	for _, c := range []struct {
		name string
		over int
		want error
		// threadUnknown: the participant has no thread yet (it never
		// started); its thread may be the largest one.
		threadUnknown bool
	}{
		{"one byte over", 1, ErrMessageTooLarge, false},
		{"exactly at the limit", 0, nil, false},
		{"one byte over a thread not known yet", 1, ErrMessageTooLarge, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			largest := strings.Repeat("\x01", idLimit) // escaped as \u0001
			var overhead int
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.ConversationID, a.TurnID, a.RPCNext = largest, largest, math.MaxInt64-1
				send := SendDescriptor{Method: "turn/steer", ClientMessageID: newMessageID(), NativeConversationID: largest, TargetTurn: largest, RPCID: a.RPCNext + 1}
				overhead = len(r.encode(MessagePayload{}, send))
				if c.threadUnknown {
					a.ConversationID = ""
				}
			})
			emoji := 60000
			text := strings.Repeat("😀", emoji) + strings.Repeat("a", liveInputLimit-overhead+c.over-4*emoji)
			if _, err := h.send("large", Primary, text); !errors.Is(err, c.want) {
				t.Fatalf("send = %v, want %v", err, c.want)
			}
		})
	}
}

// An edit's event carries its text, so edits wait for a full outbox like
// sends: with the event store down, repeated large edits of one message
// stop at the outbox bound, change nothing then, and a stop is still saved.
func TestEditsWaitForAFullOutbox(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first, _ := h.send("k1", Primary, "first")
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	second, _ := h.send("k2", Primary, "second")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	large := strings.Repeat("😀", 50000) // 200 000 bytes
	revision, refused := 1, false
	for range 64 {
		m, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: second.ID, Text: large + fmt.Sprint(revision), ExpectedRevision: revision})
		if errors.Is(err, ErrBacklog) {
			refused = true
			break
		}
		if err != nil {
			t.Fatalf("edit %d: %v", revision, err)
		}
		revision = m.Revision
	}
	if !refused {
		t.Fatal("edits never waited for the outbox")
	}
	stored := h.stored()
	payloads := 0
	h.repo.mu.Lock()
	for _, p := range h.repo.payloads {
		if p.MessageID == second.ID {
			payloads++
		}
	}
	h.repo.mu.Unlock()
	if m := h.message(second.ID); m.Revision != revision || payloads != revision {
		t.Fatalf("after the refused edit: revision %d (want %d), %d payloads", m.Revision, revision, payloads)
	}
	if size := len(stored.Outbox); size == 0 {
		t.Fatal("the outbox is empty: the event store was not down")
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatalf("stop with a full outbox: %v", err)
	}
	if h.stored().StopStatus == "" && !h.stored().Status.Terminal() {
		t.Fatal("the stop was not saved")
	}
}

// A write refused because the process's stdin is closed (it is ending, its
// end not applied yet) keeps the message accepted, with its budget: nothing
// more is written to that process, and the next process gets it once.
func TestClosedInputWaitsForTheNextProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.closedInputs = map[string]bool{execution: true} })
	calls := func() int {
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return h.executions.inputCalls[execution]
	}
	before := calls()
	m, _ := h.send("k1", Primary, "hello")
	h.eventually("refused", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 1 })
	for range 3 {
		h.clock.Add(blockedProbeMax)
		h.onRunner(func(r *runner) { r.housekeeping() })
	}
	if got := h.message(m.ID); got.State != MessageAccepted || calls() != before+1 {
		t.Fatalf("while its end is not applied: %+v, %d writes", got, calls()-before)
	}
	// The process ends; the next one takes the message.
	h.executions.end(execution, 1)
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if next := h.executionOf(Primary); next == execution || h.inputsWith(next, `"hello"`) != 1 {
		t.Fatalf("next process %s got it %d times", next, h.inputsWith(next, `"hello"`))
	}
}

// A write the runtime refused before it reached stdin (backpressure) is
// written again after a backoff: never in a tight loop, never failed.
func TestRefusedWriteIsRetriedAfterABackoff(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = maxRequeues + 2 })
	calls := func() int {
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return h.executions.inputCalls[execution]
	}
	before := calls()
	m, _ := h.send("k1", Primary, "hello")
	h.eventually("refused", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 1 })
	h.onRunner(func(r *runner) { r.housekeeping() })
	if calls() != before+1 {
		t.Fatalf("written %d times before the backoff", calls()-before)
	}
	for attempt := 2; attempt <= maxRequeues+3; attempt++ {
		h.clock.Add(blockedProbeMax)
		h.onRunner(func(r *runner) { r.housekeeping() })
		h.eventually(fmt.Sprintf("attempt %d", attempt), func() bool { return calls() == before+attempt })
	}
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if len(h.eventsOf(EventMessageDropped)) != 0 {
		t.Fatal("a refused write failed the message")
	}
	h.freshSequences(execution, maxRequeues+3)
}

// A correlated answer V1 cannot read (a turn/start result without a turn)
// gives the final unknown (unreadable_answer): the next message is sent, the
// old one is never sent again, and nothing changes it later, not a repeated
// or a valid late line with its request ID, nor a Manager restart.
func TestUnreadableAnswerIsAFinalUnknown(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	execution := h.executionOf(Primary)
	first, _ := h.send("k1", Primary, "first")
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	second, _ := h.send("k2", Primary, "second")
	rpc := h.stored().Inbox[0].Send.RPCID
	malformed := fmt.Sprintf(`{"id":%d,"result":{"turn":{}}}`+"\n", rpc)
	h.executions.push(execution, "stdout", malformed)
	h.eventually("unknown", func() bool { return h.message(first.ID).State == MessageUnknown })
	if m := h.message(first.ID); m.StateReason == nil || *m.StateReason != "unreadable_answer" {
		t.Fatalf("first = %+v", m)
	}
	h.eventually("second sending", func() bool { return h.message(second.ID).State == MessageSending })
	h.executions.push(execution, "stdout", malformed)
	h.executions.push(execution, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-late"}}}`+"\n", rpc))
	// A marker after both: once its event is stored, both were applied.
	h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"item":{"id":"marker","type":"agentMessage","text":"after the late lines"}}}`+"\n")
	marker := func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "after the late lines" })
	}
	h.eventually("late lines applied", marker)
	h.restart()
	h.onRunner(func(r *runner) { r.housekeeping() })
	// After the restart the journal is replayed from the stored cursor: the
	// replay reached the end of the output once the stored cursor is there.
	last := uint64(0)
	h.executions.mu.Lock()
	last = h.executions.processes[execution].seq
	h.executions.mu.Unlock()
	h.eventually("replayed", func() bool { return h.stored().View(Primary).Cursor >= last })
	if m := h.message(first.ID); m.State != MessageUnknown || m.DeliveredAt != nil || h.inputsWith(execution, `"first"`) != 1 {
		t.Fatalf("after the late lines and a restart: %+v, written %d times", m, h.inputsWith(execution, `"first"`))
	}
	if events := h.eventsOf(EventMessageUnknown); len(events) != 1 {
		t.Fatalf("message.unknown %d times", len(events))
	}
}

// A message sent while the sandbox provisions is stored and waits; the
// participant takes it once its process is ready.
func TestMessageSentWhileTheSandboxProvisionsWaitsForIt(t *testing.T) {
	h := newBareHarness(t)
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = false
	h.sandboxes.mu.Unlock()
	request := h.createRequest("codex", "codex")
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	m, err := h.send("k1", Primary, "early")
	if err != nil || m.State != MessageAccepted {
		t.Fatalf("send while provisioning = %+v, %v", m, err)
	}
	if h.stored().Status != StatusProvisioning {
		t.Fatalf("status %s", h.stored().Status)
	}
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = true
	h.sandboxes.mu.Unlock()
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if h.inputsWith(h.executionOf(Primary), `"early"`) != 1 {
		t.Fatal("not written once")
	}
}

// The save that makes a conversation active stores every participant's
// start with it; a document an earlier release saved active with pending
// participants (its Manager ended before the starts) is started on
// recovery, and a message stored while it provisioned is delivered once.
func TestActivationStoresItsStartsAndRecoveryStartsPendingParticipants(t *testing.T) {
	h := newBareHarness(t)
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = false
	h.sandboxes.mu.Unlock()
	request := h.createRequest("codex", "codex")
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	m, err := h.send("k1", Primary, "early")
	if err != nil {
		t.Fatal(err)
	}
	// The Manager ends while the sandbox provisions; the stored document is
	// what an earlier release left after its activation save.
	h.service.Close()
	h.repo.mu.Lock()
	stored := h.repo.pairs[h.pair.ID]
	stored.Status = StatusActive
	h.repo.pairs[h.pair.ID] = stored
	h.repo.mu.Unlock()
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = true
	h.sandboxes.mu.Unlock()
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if h.inputsWith(h.executionOf(Primary), `"early"`) != 1 || len(h.executions.order) != 1 {
		t.Fatalf("written %d times, %d executions", h.inputsWith(h.executionOf(Primary), `"early"`), len(h.executions.order))
	}
	// A normal activation: the active state is stored with the start of
	// the participant a message waits for; the other waits for its first
	// message (lazy start).
	h2 := newBareHarness(t)
	h2.sandboxes.mu.Lock()
	h2.sandboxes.ready = false
	h2.sandboxes.mu.Unlock()
	var activated *Conversation
	h2.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			if p.Status == StatusActive && activated == nil {
				stored := p.Clone()
				activated = &stored
			}
			return false
		}
	})
	c2, err := h2.service.Create(context.Background(), h2.createRequest("codex", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	h2.pair = c2
	waiting, err := h2.send("k2", Peer, "early")
	if err != nil {
		t.Fatal(err)
	}
	h2.sandboxes.mu.Lock()
	h2.sandboxes.ready = true
	h2.sandboxes.mu.Unlock()
	h2.eventually("activated", func() bool { h2.repo.mu.Lock(); defer h2.repo.mu.Unlock(); return activated != nil })
	primary, peer := activated.Participant(Primary), activated.Participant(Peer)
	if primary.State != AgentIdle || primary.StateReason != "not_started" || primary.Generation != 0 || len(primary.StartArgv) != 0 {
		t.Fatalf("the activation save stored primary %s/%s generation %d argv %d", primary.State, primary.StateReason, primary.Generation, len(primary.StartArgv))
	}
	if peer.State != AgentStarting || peer.StateReason != "started_for_input" || peer.Generation != 1 || len(peer.StartArgv) == 0 {
		t.Fatalf("the activation save stored peer %s/%s generation %d argv %d", peer.State, peer.StateReason, peer.Generation, len(peer.StartArgv))
	}
	h2.eventually("delivered", func() bool { return h2.message(waiting.ID).State == MessageDelivered })
	if len(h2.executions.order) != 1 || h2.snapshot().View(Primary).State != AgentIdle {
		t.Fatalf("%d executions, primary %s", len(h2.executions.order), h2.snapshot().View(Primary).State)
	}
}
