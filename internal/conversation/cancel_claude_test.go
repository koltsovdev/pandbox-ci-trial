package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// queueClaudeInput makes the fake CLI of execution id queue what is written
// while a turn is held, as the CLI does.
func (h *harness) queueClaudeInput(id string) {
	h.executions.mu.Lock()
	h.executions.processes[id].queueInput = true
	h.executions.mu.Unlock()
}

// claudeTexts are the texts of the user messages written to the Claude
// process of execution id, in the order of their writes.
func (h *harness) claudeTexts(id string) []string {
	var texts []string
	for _, raw := range h.executions.process(id).inputs {
		var row struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(raw, &row) == nil && row.Type == "user" && len(row.Message.Content) > 0 {
			texts = append(texts, row.Message.Content[0].Text)
		}
	}
	return texts
}

// lastTurnEnd is the data of role's last published turn end.
func (h *harness) lastTurnEnd(role Role) map[string]any {
	var data map[string]any
	for _, event := range h.eventsOf(EventAgentTurn) {
		if event.Role == role && event.Data["phase"] == "completed" {
			data = event.Data
		}
	}
	return data
}

// A cancel of a running Claude turn writes one interrupt that
// names the turn's message; the CLI's answer and the turn's own end
// complete it. The turn ends interrupted, the process and its session go
// on, and the next message runs a new turn in them. A repeated key answers
// the same operation and writes nothing more; expected_turn_id keeps its
// meaning; with no turn running the cancel is a noop.
func TestClaudeCancelInterruptsTheRunningTurn(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	if o, err := h.cancel("c0", Primary, ""); err != nil || o.State != OperationNoop || o.StateReason == nil || *o.StateReason != "no_turn" {
		t.Fatalf("cancel without a turn = %+v %v", o, err)
	}
	target := h.runningTurn("k0", "first")
	before := h.snapshot().View(Primary)
	if _, err := h.cancel("c-other", Primary, "another-turn"); !errors.Is(err, ErrTurnChanged) {
		t.Fatalf("expected another turn = %v", err)
	}
	o, err := h.cancel("c1", Primary, target)
	if err != nil || o.State != OperationRequested || o.TargetTurnID == nil || *o.TargetTurnID != target {
		t.Fatalf("cancel = %+v %v", o, err)
	}
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	done := h.operationNow(o.ID)
	if got := h.interrupts(); !slices.Equal(got, []string{fmt.Sprint([]any{before.TurnMessages[0]})}) {
		t.Fatalf("interrupts %v, the turn's messages %v", got, before.TurnMessages)
	}
	if done.StateReason != nil || done.Answer == nil || done.Answer.Outcome != answerStopped || done.TargetEnd == nil || !done.TargetEnd.Native || done.TargetEnd.Status != "interrupted" {
		t.Fatalf("operation = %+v, answer %+v, end %+v", done, done.Answer, done.TargetEnd)
	}
	if states := h.operationStates(o.ID); !slices.Equal(states, []string{"requested", "sent", "completed"}) {
		t.Fatalf("operation.state %v", states)
	}
	if end := h.lastTurnEnd(Primary); end["status"] != "interrupted" {
		t.Fatalf("the canceled turn's end = %v", end)
	}
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	if again, err := h.cancel("c1", Primary, target); err != nil || again.ID != o.ID || again.State != OperationCompleted || len(h.interrupts()) != 1 {
		t.Fatalf("repeat = %+v %v, interrupts %v", again, err, h.interrupts())
	}
	after, err := h.send("k1", Primary, "after the cancel")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("next message delivered", func() bool { return h.message(after.ID).State == MessageDelivered })
	now := h.snapshot().View(Primary)
	if turn := h.message(after.ID).TurnID; turn == nil || *turn == target || now.ExecutionID != id || now.Generation != before.Generation || now.ConversationID != before.ConversationID || h.ended(id) {
		t.Fatalf("turn %v in execution %s generation %d session %s (was %s, %d, %s)", turn, now.ExecutionID, now.Generation, now.ConversationID, id, before.Generation, before.ConversationID)
	}
}

// Until both the CLI's answer and the target's end are stored,
// nothing else is written to the participant, in either order of the two
// and across a Manager restart between them (the answer is matched by its
// stored request). A message accepted meanwhile goes after it, to a new
// turn.
func TestClaudeCancelHoldsInputUntilItsAnswerAndItsTargetsEnd(t *testing.T) {
	for _, endFirst := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("end_first=%v/restart=%v", endFirst, restart), func(t *testing.T) {
				h := newSoloHarness(t, "claude")
				id := h.holdTurns(Primary)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptEndFirst, f.interruptSplit = endFirst, true })
				target := h.runningTurn("k0", "first")
				o, err := h.cancel("c1", Primary, target)
				if err != nil {
					t.Fatal(err)
				}
				h.eventually("first half stored", func() bool {
					stored := storedOperation(h.stored(), o.ID)
					return stored != nil && stored.Request != nil && stored.Request.RequestID == claudeCancelRequestPrefix+o.ID && (stored.Answer != nil || stored.TargetEnd != nil)
				})
				after, err := h.send("k1", Primary, "after the cancel")
				if err != nil {
					t.Fatal(err)
				}
				if restart {
					h.restart()
					h.attached(Primary)
				}
				for range 3 {
					h.tick(blockedProbeMax)
				}
				if writes := h.writesOf(id, "after the cancel"); writes != 0 || h.operationNow(o.ID).State != OperationSent {
					t.Fatalf("written %d times beside an unsettled cancel (%s)", writes, h.operationNow(o.ID).State)
				}
				if busy := h.snapshot().Snapshot().Participants[0].Busy; !slices.Contains(busy, BusyOperation) {
					t.Fatalf("busy = %v", busy)
				}
				h.flushInterrupt(id)
				h.eventually("cancel completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
				h.eventually("next message delivered", func() bool { return h.message(after.ID).State == MessageDelivered })
				if done := h.operationNow(o.ID); len(h.interrupts()) != 1 || done.StateReason != nil || done.Answer.Outcome != answerStopped {
					t.Fatalf("interrupts %v, operation %+v", h.interrupts(), done)
				}
				if turn := h.message(after.ID).TurnID; turn == nil || *turn == target {
					t.Fatalf("the next message joined the canceled turn: %v", turn)
				}
			})
		}
	}
}

// A Claude turn that ended on its own before the CLI read the
// interrupt. The CLI answers that it stopped nothing (idle with no turn
// under way, spared while a later message's turn runs), and the cancel
// completes as target_ended once that end is stored, with the answer it
// got.
func TestClaudeCancelOfATurnThatEndedOnItsOwn(t *testing.T) {
	for _, disposition := range []string{answerIdle, answerSpared} {
		t.Run(disposition, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			id := h.holdTurns(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"interrupt": true} })
			h.runningTurn("k0", "first")
			o, err := h.cancel("c1", Primary, "")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("interrupt written", func() bool {
				return h.writesOf(id, `"control_request"`) == 1 && h.operationNow(o.ID).State == OperationSent
			})
			h.releaseClaudeTurn(id)
			h.eventually("end stored", func() bool {
				stored := storedOperation(h.stored(), o.ID)
				return stored != nil && stored.TargetEnd != nil && stored.TargetEnd.Native
			})
			if state := h.operationNow(o.ID).State; state != OperationSent {
				t.Fatalf("settled before its answer: %s", state)
			}
			h.executions.push(id, "stdout", `{"type":"control_response","response":{"subtype":"success","request_id":"cancel-`+o.ID+`","response":{"turn":"`+disposition+`","still_queued":[]}}}`+"\n")
			h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
			if done := h.operationNow(o.ID); done.StateReason == nil || *done.StateReason != "target_ended" || done.Answer.Outcome != disposition || done.TargetEnd.Status != "completed" {
				t.Fatalf("operation = %+v, answer %+v, end %+v", done, done.Answer, done.TargetEnd)
			}
		})
	}
}

// The target ended on its own
// before the CLI read the interrupt, and the CLI had started a turn of its
// own since. The interrupt stops that turn (the CLI answers stopped), and
// the operation shows what happened: its target ended completed, not
// interrupted. The turn of a later message is never stopped (the CLI's
// spared, above).
func TestClaudeLateInterruptStopsATurnTheCLIStartedSince(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"interrupt": true} })
	target := h.runningTurn("k0", "first")
	o, err := h.cancel("c1", Primary, target)
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("interrupt written", func() bool { return h.writesOf(id, `"control_request"`) == 1 })
	h.releaseClaudeTurn(id)
	h.eventually("the target's end stored", func() bool {
		stored := storedOperation(h.stored(), o.ID)
		return stored != nil && stored.TargetEnd != nil
	})
	h.ownClaudeTurn(id, "own-after-target")
	session := h.snapshot().View(Primary).ConversationID
	h.executions.push(id, "stdout", `{"type":"control_response","response":{"subtype":"success","request_id":"cancel-`+o.ID+`","response":{"turn":"stopped","still_queued":[]}}}`+"\n"+
		`{"type":"result","subtype":"error_during_execution","is_error":true,"uuid":"result-own","session_id":"`+session+`"}`+"\n")
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	done := h.operationNow(o.ID)
	if done.StateReason != nil || done.Answer.Outcome != answerStopped || done.TargetEnd.Status != "completed" || !done.TargetEnd.Native {
		t.Fatalf("operation = %+v, answer %+v, end %+v", done, done.Answer, done.TargetEnd)
	}
	h.eventually("the turn of its own ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	if end := h.lastTurnEnd(Primary); end["status"] != "interrupted" || end["kind"] != turnBackground {
		t.Fatalf("the stopped turn's end = %v", end)
	}
}

// A target whose end V1 read before the interrupt's write gets
// no interrupt at all: the cancel is a noop (target_ended).
func TestClaudeCancelIsNotWrittenOnceTheTargetEnded(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.runningTurn("k0", "first")
	failing := true
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			return failing && len(p.Operations) == 1 && p.Operations[0].State == OperationSent
		}
	})
	o, err := h.cancel("c1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	// The save that marks it sent fails, so its interrupt is not written
	// yet; meanwhile the turn ends on its own, and V1 reads that end.
	h.releaseClaudeTurn(id)
	h.eventually("the target's end read", func() bool {
		ready := false
		h.onRunner(func(r *runner) { ready = r.conv.Participant(Primary).State == AgentReady })
		return ready
	})
	h.fault(func(*memoryRepository, *fakeExecutions) { failing = false })
	h.eventually("noop", func() bool {
		h.tick(time.Minute)
		return h.operationNow(o.ID).State == OperationNoop
	})
	if got, reason := h.interrupts(), h.operationNow(o.ID).StateReason; len(got) != 0 || reason == nil || *reason != "target_ended" {
		t.Fatalf("interrupted %v, reason %v", got, reason)
	}
}

// A turn the CLI started on its own has no message of its own.
// Its cancel names the messages of the latest turn a message of V1's
// opened in the process, which the CLI stops it by. In a process that has
// run no such turn nothing names it: the cancel and an interrupt message
// are refused (409 turn_not_cancelable), and a plain message still goes.
func TestClaudeCancelOfATurnTheCLIStartedOnItsOwn(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.ownClaudeTurn(id, "own-unnamed")
	if _, err := h.cancel("c0", Primary, ""); !errors.Is(err, ErrTurnNotCancelable) {
		t.Fatalf("cancel of a turn nothing names = %v", err)
	}
	if _, err := h.sendInterrupt("k-interrupt", Primary, "stop"); !errors.Is(err, ErrTurnNotCancelable) {
		t.Fatalf("interrupt message into a turn nothing names = %v", err)
	}
	if got := h.interrupts(); len(got) != 0 {
		t.Fatalf("interrupts written: %v", got)
	}
	h.executions.mu.Lock()
	h.executions.processes[id].claudeOwn = false
	h.executions.mu.Unlock()
	h.executions.push(id, "stdout", `{"type":"result","subtype":"success","is_error":false,"uuid":"result-own","session_id":"`+h.snapshot().View(Primary).ConversationID+`"}`+"\n")
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })

	first, err := h.send("k0", Primary, "first")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("first turn over", func() bool {
		return h.message(first.ID).State == MessageDelivered && h.snapshot().View(Primary).State == AgentReady
	})
	h.ownClaudeTurn(id, "own-named")
	if names := h.stored().View(Primary).InterruptNames; !slices.Equal(names, []string{first.ID}) {
		t.Fatalf("stored names %v, want the latest message turn's %s", names, first.ID)
	}
	o, err := h.cancel("c1", Primary, "own-named")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	if got := h.interrupts(); !slices.Equal(got, []string{fmt.Sprint([]any{first.ID})}) {
		t.Fatalf("interrupts %v, want the message of the latest message turn %s", got, first.ID)
	}
	if end := h.lastTurnEnd(Primary); end["status"] != "interrupted" || end["kind"] != turnBackground {
		t.Fatalf("the canceled turn's end = %v", end)
	}
	if done := h.operationNow(o.ID); done.Answer.Outcome != answerStopped || done.TargetEnd.Status != "interrupted" || h.ended(id) {
		t.Fatalf("operation = %+v", done)
	}
}

// Older snapshots of a running Claude turn have no stored message names.
// On recovery the Manager uses the turn's own messages to cancel it.
func TestClaudeCancelOfATurnAnEarlierReleaseSaved(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.holdTurns(Primary)
	target := h.runningTurn("k0", "first")
	messages := h.snapshot().View(Primary).TurnMessages
	h.restartAfter(func() {
		h.repo.mu.Lock()
		stored := h.repo.pairs[h.pair.ID]
		stored.Participants = slices.Clone(stored.Participants)
		stored.Participants[Primary.index()].InterruptNames = nil
		h.repo.pairs[h.pair.ID] = stored
		h.repo.mu.Unlock()
	})
	if names := h.stored().View(Primary).InterruptNames; len(names) != 0 || len(messages) != 1 {
		t.Fatalf("stored names %v, turn messages %v", names, messages)
	}
	// 503 turn_unknown until the new Manager has read the process's output.
	var o Operation
	h.eventually("cancel accepted", func() bool {
		var err error
		o, err = h.cancel("c1", Primary, target)
		return err == nil
	})
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	if got := h.interrupts(); !slices.Equal(got, []string{fmt.Sprint([]any{messages[0]})}) {
		t.Fatalf("interrupts %v, want the turn's message %s", got, messages[0])
	}
	if done := h.operationNow(o.ID); done.Answer.Outcome != answerStopped || done.TargetEnd.Status != "interrupted" {
		t.Fatalf("operation = %+v", done)
	}
}

// An interrupt names at most eight valid UUIDs: the CLI reads
// any other selector as none and stops whatever turn runs.
func TestClaudeInterruptNamesAreASelectorTheCLIReads(t *testing.T) {
	var many []string
	for range 12 {
		many = append(many, newMessageID())
	}
	if got := interruptNames(many); !slices.Equal(got, many[:claudeInterruptNamesLimit]) {
		t.Fatalf("names of a turn with 12 messages = %v", got)
	}
	if got := interruptNames([]string{"not-a-uuid", many[0], ""}); !slices.Equal(got, many[:1]) {
		t.Fatalf("names beside invalid ones = %v", got)
	}
	a := Participant{TurnMessages: []string{"not-a-uuid"}}
	if got := a.claudeNames(); len(got) != 0 {
		t.Fatalf("a turn without a valid name is named %v", got)
	}
	var request struct {
		Request struct {
			Subtype string   `json:"subtype"`
			Names   []string `json:"for_user_message_uuids"`
		} `json:"request"`
		ID string `json:"request_id"`
	}
	line := claudeInterrupt("cancel-1", many[:2])
	if err := json.Unmarshal(bytes.TrimSpace(line), &request); err != nil || request.ID != "cancel-1" || request.Request.Subtype != "interrupt" || !slices.Equal(request.Request.Names, many[:2]) {
		t.Fatalf("interrupt %s: %+v %v", line, request, err)
	}
	if bytes.Contains(line, []byte("cancel_queued")) || bytes.Contains(line, []byte("spare_background_tasks")) {
		t.Fatalf("the interrupt asks for more than the turn's stop: %s", line)
	}
}

// A CLI that does not read the selector answers without saying
// what it did; with the target's own end the cancel completes, as a Codex
// one does. An answer V1 cannot read ends it unknown.
func TestClaudeCancelAnswersWithoutADisposition(t *testing.T) {
	for name, want := range map[string]struct{ state, outcome, reason string }{
		"unselected": {OperationCompleted, answerAccepted, ""},
		"malformed":  {OperationUnknown, answerUnreadable, "unreadable_answer"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			h.holdTurns(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.interruptUnselected, f.interruptMalformed = name == "unselected", name == "malformed"
			})
			h.runningTurn("k0", "first")
			o, err := h.cancel("c1", Primary, "")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("answered", func() bool { return h.operationNow(o.ID).Answer != nil })
			if name == "malformed" {
				// The fake CLI stopped nothing it could report: the turn ends
				// on its own.
				h.releaseClaudeTurn(h.executionOf(Primary))
			}
			h.eventually("settled", func() bool { return h.operationNow(o.ID).Finished() })
			done := h.operationNow(o.ID)
			reason := ""
			if done.StateReason != nil {
				reason = *done.StateReason
			}
			if done.State != want.state || done.Answer.Outcome != want.outcome || reason != want.reason {
				t.Fatalf("operation = %+v, answer %+v", done, done.Answer)
			}
		})
	}
}

// An error answer of the CLI does not say what the interrupt
// did: the cancel is unknown (error_answer), and only once its target
// ended. Until then the input it holds waits; then it goes.
func TestClaudeCancelAnsweredWithAnError(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptError = true })
	target := h.runningTurn("k0", "first")
	o, err := h.cancel("c1", Primary, target)
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("answered", func() bool { return h.operationNow(o.ID).Answer != nil })
	after, err := h.send("k1", Primary, "after the cancel")
	if err != nil {
		t.Fatal(err)
	}
	h.tick(blockedProbeMax)
	if open := h.operationNow(o.ID); open.State != OperationSent || open.Answer.Outcome != answerError || open.Answer.Message != "interrupt failed" ||
		h.writesOf(id, "after the cancel") != 0 || h.snapshot().View(Primary).TurnID != target {
		t.Fatalf("before the target's end: operation %+v answer %+v, %d writes", open, open.Answer, h.writesOf(id, "after the cancel"))
	}
	// The interrupt stopped nothing the CLI reported: the turn ends on its own.
	h.releaseClaudeTurn(id)
	h.eventually("settled", func() bool { return h.operationNow(o.ID).Finished() })
	done := h.operationNow(o.ID)
	if done.State != OperationUnknown || done.StateReason == nil || *done.StateReason != "error_answer" || done.Answer.Outcome != answerError ||
		done.TargetEnd == nil || done.TargetEnd.Status != "completed" {
		t.Fatalf("operation = %+v, answer %+v, end %+v", done, done.Answer, done.TargetEnd)
	}
	h.eventually("held message delivered", func() bool { return h.message(after.ID).State == MessageDelivered })
	if turn := h.message(after.ID).TurnID; turn == nil || *turn == target || h.writesOf(id, "after the cancel") != 1 {
		t.Fatalf("the held message: turn %v, %d writes", turn, h.writesOf(id, "after the cancel"))
	}
}

// The names belong to one process. After the process that ran
// a turn for a message ended, a turn its successor starts on its own has
// no name: it is refused (409 turn_not_cancelable) and nothing is written,
// never an interrupt naming a message of the process before.
func TestClaudeInterruptNamesEndWithTheirProcess(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	first, err := h.send("k0", Primary, "first")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("first turn over", func() bool {
		return h.message(first.ID).State == MessageDelivered && h.snapshot().View(Primary).State == AgentReady
	})
	if names := h.stored().View(Primary).InterruptNames; !slices.Equal(names, []string{first.ID}) {
		t.Fatalf("stored names %v, want %s", names, first.ID)
	}
	h.executions.end(id, 1)
	h.eventually("the next process is ready", func() bool {
		a := h.snapshot().View(Primary)
		return a.ExecutionID != "" && a.ExecutionID != id && a.State == AgentReady
	})
	next := h.executionOf(Primary)
	if names := h.stored().View(Primary).InterruptNames; len(names) != 0 {
		t.Fatalf("names of the ended process are still stored: %v", names)
	}
	h.ownClaudeTurn(next, "own-resumed")
	if _, err := h.cancel("c1", Primary, "own-resumed"); !errors.Is(err, ErrTurnNotCancelable) {
		t.Fatalf("cancel of a turn of the next process's own = %v", err)
	}
	if got := h.interrupts(); len(got) != 0 {
		t.Fatalf("interrupts written: %v", got)
	}
}

// A message with delivery interrupt works for Claude as the
// cancel does. What the CLI had queued before it (a message V1 wrote into
// the canceled turn that the turn did not take in) is not lost and runs
// first; the interrupt message follows it, then what was accepted after
// it: every message is written once, in the order of its acceptance, and
// none enters the canceled turn.
func TestClaudeInterruptDeliveryKeepsTheOrderOfQueuedInput(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.queueClaudeInput(id)
	target := h.runningTurn("k0", "first")
	queued, err := h.send("k1", Primary, "queued before the cancel")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("received by the CLI", func() bool { return h.message(queued.ID).ReceivedAt != nil })
	m, err := h.sendInterrupt("k2", Primary, "stop and do this")
	if err != nil || m.Delivery != DeliveryInterrupt {
		t.Fatalf("send = %+v %v", m, err)
	}
	later, err := h.send("k3", Primary, "accepted after the interrupt")
	if err != nil {
		t.Fatal(err)
	}
	var cancel Operation
	for _, event := range h.eventsOf(EventOperationState) {
		if event.Data["message_id"] == m.ID {
			cancel = h.operationNow(fmt.Sprint(event.Data["operation_id"]))
		}
	}
	if cancel.ID == "" || cancel.TargetTurnID == nil || *cancel.TargetTurnID != target {
		t.Fatalf("the cancel of the interrupt message: %+v", cancel)
	}
	h.eventually("canceled", func() bool { return h.operationNow(cancel.ID).State == OperationCompleted })
	for _, message := range []Message{queued, m, later} {
		h.eventually("delivered "+message.ID, func() bool {
			if h.message(message.ID).State == MessageDelivered {
				return true
			}
			h.releaseClaudeTurn(id) // the held turn before it ends on its own
			return false
		})
	}
	order := h.claudeTexts(id)
	if want := []string{"first", "queued before the cancel", "stop and do this", "accepted after the interrupt"}; !slices.Equal(order, want) || len(h.interrupts()) != 1 {
		t.Fatalf("written %q, want %q; interrupts %v", order, want, h.interrupts())
	}
	turns := map[string]bool{target: true}
	for _, message := range []Message{queued, m, later} {
		turn := h.message(message.ID).TurnID
		if turn == nil || turns[*turn] {
			t.Fatalf("message %s ran in turn %v, want a turn of its own after the canceled one (%v)", message.ID, turn, turns)
		}
		turns[*turn] = true
	}
}

// In a conversation of two the partner keeps working while a
// Claude turn is canceled: nothing is written to its process and its turn
// runs on. A partner message accepted while the cancel is open waits for
// it and is delivered once.
func TestClaudeCancelLeavesThePartnerWorking(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary, peer := h.holdTurns(Primary), h.holdTurns(Peer)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptSplit = true })
	target := h.runningTurn("k0", "first")
	if _, err := h.send("k1", Peer, "work on your own"); err != nil {
		t.Fatal(err)
	}
	h.eventually("partner working", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
	partnerTurn := h.snapshot().View(Peer).TurnID
	o, err := h.cancel("c1", Primary, target)
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("interrupt answered", func() bool {
		stored := storedOperation(h.stored(), o.ID)
		return stored != nil && stored.Answer != nil
	})
	replies := len(h.executions.process(peer).replies)
	h.executions.sendToPeer(peer, "request-1", "a note from the partner")
	h.eventually("partner message accepted", func() bool { return len(h.executions.process(peer).replies) > replies })
	decision := h.executions.process(peer).replies[replies]
	if !decision.OK {
		t.Fatalf("the partner's message was refused: %+v", decision)
	}
	h.tick(blockedProbeMax)
	if writes := h.writesOf(primary, "a note from the partner"); writes != 0 {
		t.Fatalf("the partner's message was written %d times beside the open cancel", writes)
	}
	h.flushInterrupt(primary)
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	h.eventually("partner message delivered", func() bool { return h.message(decision.MessageID).State == MessageDelivered })
	if writes := h.writesOf(primary, "a note from the partner"); writes != 1 {
		t.Fatalf("the partner's message was written %d times, want once", writes)
	}
	partner := h.snapshot().View(Peer)
	if partner.State != AgentWorking || partner.TurnID != partnerTurn || partner.ExecutionID != peer || h.ended(peer) || h.writesOf(peer, "turn/interrupt") != 0 {
		t.Fatalf("the partner after the cancel: state %s turn %s (was %s), interrupts to it %d", partner.State, partner.TurnID, partnerTurn, h.writesOf(peer, "turn/interrupt"))
	}
}
