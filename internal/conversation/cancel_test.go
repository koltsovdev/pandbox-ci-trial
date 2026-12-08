package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func (h *harness) cancel(key string, role Role, expected string) (Operation, error) {
	return h.service.RequestOperation(context.Background(), OperationRequestInput{OwnerID: "owner", ConversationID: h.pair.ID, Role: role,
		Kind: OperationCancel, IdempotencyKey: key, ExpectedTurnID: expected})
}

// operationNow is an operation in its current state: open, finished or
// archived.
func (h *harness) operationNow(id string) Operation {
	h.t.Helper()
	if o, found := h.snapshot().operationView(id); found {
		return o
	}
	o, err := h.repo.OperationOutcome(context.Background(), h.pair.ID, id)
	if err != nil {
		h.t.Fatalf("operation %s: %v", id, err)
	}
	return o
}

func (h *harness) operationStates(id string) []string {
	var states []string
	for _, event := range h.eventsOf(EventOperationState) {
		if event.Data["operation_id"] == id {
			states = append(states, fmt.Sprint(event.Data["state"]))
		}
	}
	return states
}

func (h *harness) interrupts() []string {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	return slices.Clone(h.executions.interrupts)
}

// holdTurns keeps the turns of role's process running until released.
func (h *harness) holdTurns(role Role) string {
	id := h.executionOf(role)
	h.executions.mu.Lock()
	h.executions.processes[id].hold = true
	h.executions.mu.Unlock()
	return id
}

// runningTurn sends text and waits until its turn runs.
func (h *harness) runningTurn(key, text string) string {
	h.t.Helper()
	if _, err := h.send(key, Primary, text); err != nil {
		h.t.Fatal(err)
	}
	h.eventually("turn running", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
	return h.snapshot().View(Primary).TurnID
}

// A cancel of a Codex turn interrupts exactly its
// target; until both its answer and the target's end are stored, nothing
// else is written to the participant, in either order of the two and
// across a Manager restart between them. A message accepted meanwhile goes
// after it, to a new turn.
func TestCodexCancelHoldsInputUntilItsAnswerAndItsTargetsEnd(t *testing.T) {
	for _, endFirst := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("end_first=%v/restart=%v", endFirst, restart), func(t *testing.T) {
				h := newSoloHarness(t, "codex")
				id := h.holdTurns(Primary)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptEndFirst, f.interruptSplit = endFirst, true })
				target := h.runningTurn("k0", "first")
				o, err := h.cancel("c1", Primary, target)
				if err != nil || o.State != OperationRequested || o.TargetTurnID == nil || *o.TargetTurnID != target {
					t.Fatalf("cancel = %+v %v", o, err)
				}
				h.eventually("interrupt written", func() bool { return len(h.interrupts()) == 1 })
				h.eventually("first half stored", func() bool {
					stored := storedOperation(h.stored(), o.ID)
					return stored != nil && (stored.Answer != nil || stored.TargetEnd != nil)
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
				done := h.operationNow(o.ID)
				if got := h.interrupts(); !slices.Equal(got, []string{target}) || done.StateReason != nil || done.CompletedAt == nil {
					t.Fatalf("interrupts %v, operation %+v", got, done)
				}
				if states := h.operationStates(o.ID); !slices.Equal(states, []string{"requested", "sent", "completed"}) {
					t.Fatalf("operation.state %v", states)
				}
				if turn := h.message(after.ID).TurnID; turn == nil || *turn == target {
					t.Fatalf("the next message joined the canceled turn: %v", turn)
				}
			})
		}
	}
}

func storedOperation(p Conversation, id string) *Operation {
	for index := range p.Operations {
		if p.Operations[index].ID == id {
			return &p.Operations[index]
		}
	}
	return nil
}

// An answer V1 cannot read proves neither that the
// interrupt ran nor that it did not: the cancel keeps the input held until
// its target's end (also after a restart), then ends unknown.
func TestUnreadableCancelAnswerHoldsUntilTheTargetEnds(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptMalformed, f.interruptSplit = true, true })
			h.runningTurn("k0", "first")
			o, err := h.cancel("c1", Primary, "")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("answer stored", func() bool {
				stored := storedOperation(h.stored(), o.ID)
				return stored != nil && stored.Answer != nil && stored.Answer.Outcome == answerUnreadable
			})
			after, _ := h.send("k1", Primary, "after the cancel")
			if restart {
				h.restart()
				h.attached(Primary)
			}
			h.tick(blockedProbeMax)
			if writes := h.writesOf(id, "after the cancel"); writes != 0 || h.operationNow(o.ID).State != OperationSent {
				t.Fatalf("an unreadable answer released the input: %d writes, %s", writes, h.operationNow(o.ID).State)
			}
			h.flushInterrupt(id)
			h.eventually("unknown", func() bool { return h.operationNow(o.ID).State == OperationUnknown })
			if reason := h.operationNow(o.ID).StateReason; reason == nil || *reason != "unreadable_answer" {
				t.Fatalf("reason = %v", reason)
			}
			h.eventually("next message delivered", func() bool { return h.message(after.ID).State == MessageDelivered })
		})
	}
}

// A cancel with no running turn is a noop in the save
// that accepts it; its key keeps answering that noop after a turn starts.
// Keys are one space: a message's key cannot name a cancel, nor a cancel's
// key a message.
func TestCancelKeysAndNoop(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdTurns(Primary)
	o, err := h.cancel("c1", Primary, "")
	if err != nil || o.State != OperationNoop || o.StateReason == nil || *o.StateReason != "no_turn" {
		t.Fatalf("cancel without a turn = %+v %v", o, err)
	}
	target := h.runningTurn("k0", "first")
	if again, err := h.cancel("c1", Primary, ""); err != nil || again.ID != o.ID || again.State != OperationNoop {
		t.Fatalf("repeat = %+v %v", again, err)
	}
	if _, err := h.cancel("c1", Primary, target); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("the key with another request = %v", err)
	}
	if _, err := h.cancel("k0", Primary, ""); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("a message's key = %v", err)
	}
	if _, err := h.send("c1", Primary, "text"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("a cancel's key for a message = %v", err)
	}
	if _, err := h.cancel("c2", Primary, "turn-other"); !errors.Is(err, ErrTurnChanged) {
		t.Fatalf("expected another turn = %v", err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/interrupt": true} })
	open, err := h.cancel("c3", Primary, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.cancel("c4", Primary, target); !errors.Is(err, ErrOperationInProgress) {
		t.Fatalf("a second cancel = %v", err)
	}
	if again, err := h.cancel("c3", Primary, target); err != nil || again.ID != open.ID {
		t.Fatalf("repeat of the open one = %+v %v", again, err)
	}
}

// An interrupt that is never answered holds the input
// until its process ends; the cancel is unknown then, and the message that
// waited goes to the next process.
func TestUnansweredCancelSettlesWithItsProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/interrupt": true} })
	h.runningTurn("k0", "first")
	o, err := h.cancel("c1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("sent", func() bool { return h.operationNow(o.ID).State == OperationSent })
	after, _ := h.send("k1", Primary, "after the cancel")
	h.tick(blockedProbeMax)
	if writes := h.writesOf(id, "after the cancel"); writes != 0 {
		t.Fatalf("written %d times", writes)
	}
	h.executions.end(id, 1)
	h.eventually("unknown", func() bool { return h.operationNow(o.ID).State == OperationUnknown })
	h.eventually("delivered by the next process", func() bool { return h.message(after.ID).State == MessageDelivered })
}

// A message whose sending save was stored but whose
// write a crash prevented is not written through an open cancel by the
// next Manager's resolution: it is written once the cancel settled.
func TestUnwrittenMessageWaitsForACancelAcceptedAfterACrash(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.runningTurn("k0", "first")
	hold, caught := make(chan struct{}), make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.holdInputs, f.holdCaughtUp, f.interruptSplit = hold, caught, true
	})
	h.crashWhileWriting(hold, "never written", nil)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdCaughtUp = nil })
	close(caught)
	h.attached(Primary)
	o, err := h.cancel("c1", Primary, "")
	if err != nil || o.State != OperationRequested {
		t.Fatalf("cancel = %+v %v", o, err)
	}
	h.eventually("answered", func() bool {
		stored := storedOperation(h.stored(), o.ID)
		return stored != nil && stored.Answer != nil
	})
	for range 4 {
		h.tick(blockedProbeMax)
	}
	if writes := h.writesOf(id, "never written"); writes != 0 {
		t.Fatalf("written %d times through the open cancel", writes)
	}
	h.flushInterrupt(id)
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	m, err := h.send("k1", Primary, "never written") // the key answers the message
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool {
		h.tick(blockedProbeMax)
		return h.message(m.ID).State == MessageDelivered
	})
}

// A target turn whose end V1 concluded itself (the
// next turn's start came first) is over, but how it ended is not known: a
// cancel the provider accepted is unknown then, never completed.
func TestCancelOfATurnWhoseEndWasNotObservedIsUnknown(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptSplit = true })
	h.runningTurn("k0", "first")
	o, err := h.cancel("c1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("answered", func() bool {
		stored := storedOperation(h.stored(), o.ID)
		return stored != nil && stored.Answer != nil && stored.Answer.Outcome == answerAccepted
	})
	h.executions.push(id, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-9"}}}`+"\n")
	h.eventually("unknown", func() bool { return h.operationNow(o.ID).State == OperationUnknown })
	if done := h.operationNow(o.ID); done.StateReason == nil || *done.StateReason != "end_not_observed" || done.TargetEnd == nil || done.TargetEnd.Native {
		t.Fatalf("operation = %+v", done)
	}
}

// A Codex notice reserved with its request before a
// cancel was accepted, but written only after (its effect runs after the
// save), is not written through the cancel: it is due again, without
// spending a retry, and handed over once the cancel settled.
func TestNoticeReservedBeforeACancelWaitsForIt(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptSplit = true })
	h.runningTurn("k0", "first")
	var accepted Operation
	h.onRunner(func(r *runner) {
		r.batch(func() {
			a := r.conv.Participant(Primary)
			a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
			r.sendNotices(Primary) // reserves its request; the write waits for the save
			command := OperationCommand{ConversationID: r.conv.ID, OperationID: newMessageID(), Kind: OperationCancel, Role: Primary}
			accepted, _ = r.acceptOperation(command)
		})
	})
	if accepted.State != OperationRequested {
		t.Fatalf("cancel = %+v", accepted)
	}
	h.eventually("interrupt answered", func() bool {
		stored := storedOperation(h.stored(), accepted.ID)
		return stored != nil && stored.Answer != nil
	})
	h.tick(blockedProbeMax)
	if writes := h.writesOf(id, "notice text"); writes != 0 {
		t.Fatalf("the notice was written %d times through the cancel", writes)
	}
	primary := h.snapshot().View(Primary)
	if open := primary.openNotice("notice-1"); open == nil || open.SentTo != 0 || open.HandedAt != nil {
		t.Fatalf("the notice is not due again: %+v", open)
	}
	h.flushInterrupt(id)
	h.eventually("completed", func() bool { return h.operationNow(accepted.ID).State == OperationCompleted })
	h.eventually("notice written", func() bool {
		h.tick(blockedProbeMax)
		return h.writesOf(id, "notice text") == 1
	})
}

// A notice steer refused while a cancel is open is not
// rerouted through it (its turn/start would start a turn the cancel must
// not see): it is due again and handed over once the cancel settled.
func TestNoticeRefusedDuringACancelIsNotRerouted(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.interruptSplit, f.silent = true, map[string]bool{"turn/steer": true}
	})
	h.runningTurn("k0", "first")
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Primary)
	})
	h.eventually("notice steered", func() bool { return h.writesOf(id, "notice text") == 1 })
	steer := h.requestOf(id, "turn/steer")
	o, err := h.cancel("c1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("interrupt answered", func() bool {
		stored := storedOperation(h.stored(), o.ID)
		return stored != nil && stored.Answer != nil
	})
	h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"no active turn to steer"}}`+"\n", steer))
	h.eventually("notice due again", func() bool {
		primary := h.snapshot().View(Primary)
		open := primary.openNotice("notice-1")
		return open != nil && open.SentTo == 0
	})
	if writes := h.writesOf(id, "notice text"); writes != 1 {
		t.Fatalf("the refused notice was rerouted through the cancel: %d writes", writes)
	}
	h.flushInterrupt(id)
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	h.eventually("notice handed over again", func() bool {
		h.tick(blockedProbeMax)
		return h.writesOf(id, "notice text") == 2
	})
}

func (h *harness) sendInterrupt(key string, to Role, text string) (Message, error) {
	h.t.Helper()
	return h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: key, To: to, Text: text, Delivery: DeliveryInterrupt})
}

// A message with delivery interrupt opens a cancel of
// the turn running at its acceptance, in the save that accepts it, and goes
// once that cancel settled, to a new turn; its key answers the message.
// With no turn running nothing is canceled.
func TestInterruptDeliveryCancelsTheRunningTurnFirst(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.interruptSplit = true })
	target := h.runningTurn("k0", "first")
	m, err := h.sendInterrupt("k1", Primary, "stop and do this")
	if err != nil || m.Delivery != DeliveryInterrupt {
		t.Fatalf("send = %+v %v", m, err)
	}
	var cancel Operation
	for _, o := range h.stored().Operations {
		if o.MessageID == m.ID {
			cancel = o
		}
	}
	if cancel.ID == "" || cancel.TargetTurnID == nil || *cancel.TargetTurnID != target {
		t.Fatalf("the cancel was not stored with the message: %+v", h.stored().Operations)
	}
	h.eventually("interrupt answered", func() bool {
		stored := storedOperation(h.stored(), cancel.ID)
		return stored != nil && stored.Answer != nil
	})
	h.tick(blockedProbeMax)
	if writes := h.writesOf(id, "stop and do this"); writes != 0 {
		t.Fatalf("the message was written %d times before its cancel settled", writes)
	}
	h.flushInterrupt(id)
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if turn := h.message(m.ID).TurnID; turn == nil || *turn == target || h.operationNow(cancel.ID).State != OperationCompleted {
		t.Fatalf("turn %v, cancel %+v", turn, h.operationNow(cancel.ID))
	}
	if again, err := h.sendInterrupt("k1", Primary, "stop and do this"); err != nil || again.ID != m.ID {
		t.Fatalf("repeat = %+v %v", again, err)
	}
	// No turn runs: nothing is canceled.
	h.eventually("next turn running", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
	h.executions.mu.Lock()
	h.executions.completeTurnLocked(h.executions.processes[id])
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	operations := len(h.eventsOf(EventOperationState))
	idle, err := h.sendInterrupt("k2", Primary, "nothing to cancel")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool { return h.message(idle.ID).State == MessageDelivered })
	if got := len(h.eventsOf(EventOperationState)); got != operations {
		t.Fatalf("an operation was opened with no turn running: %d events, was %d", got, operations)
	}
}

// steerNotice hands role a notice whose steer the app-server leaves
// unanswered, and returns that steer's request ID.
func (h *harness) steerNotice(id string) int64 {
	h.t.Helper()
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Primary)
	})
	h.eventually("notice steered", func() bool { return h.writesOf(id, "notice text") == 1 })
	return h.requestOf(id, "turn/steer")
}

// Once the provider named another turn active than the
// open one V1 observed (a refusal naming it, a start answer), V1 does not
// know which turn runs until a native boundary: a cancel is 503
// turn_unknown then, also after a Manager restart, and never interrupts
// the old turn's ID (a stale turn/interrupt hits the active turn). The
// next turn's start settles it.
func TestCancelWaitsForTheTurnTheProviderNamed(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			observed := h.runningTurn("k0", "first")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/steer": true} })
			steer := h.steerNotice(id)
			h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"expected active turn id `+"`%s`"+` but found `+"`turn-B`"+`"}}`+"\n", steer, observed))
			h.eventually("named turn stored", func() bool { return h.stored().View(Primary).PendingTurn == "turn-B" })
			if restart {
				h.restart()
				h.attached(Primary)
			}
			for _, expected := range []string{observed, ""} {
				if _, err := h.cancel("c-"+expected, Primary, expected); !errors.Is(err, ErrTurnUnknown) {
					t.Fatalf("cancel expecting %q = %v", expected, err)
				}
			}
			if got := h.interrupts(); len(got) != 0 {
				t.Fatalf("interrupted %v", got)
			}
			h.executions.push(id, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-B"}}}`+"\n")
			h.eventually("turn-B observed", func() bool { return h.snapshot().View(Primary).TurnID == "turn-B" })
			o, err := h.cancel("c2", Primary, "")
			if err != nil || o.TargetTurnID == nil || *o.TargetTurnID != "turn-B" {
				t.Fatalf("cancel = %+v %v", o, err)
			}
			h.eventually("interrupted", func() bool { return slices.Equal(h.interrupts(), []string{"turn-B"}) })
		})
	}
}

// A notice's turn/start whose answer was not read may
// start the next turn before an interrupt is read: a cancel waits for it,
// by the notice's saved request also after a Manager restart. A start
// answer naming another turn ends the wait without the interrupt: its
// target is over.
func TestCancelWaitsForANoticeStartInFlight(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			h.runningTurn("k0", "first")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.silent = map[string]bool{"turn/steer": true, "turn/start": true}
			})
			steer := h.steerNotice(id)
			h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"no active turn to steer"}}`+"\n", steer))
			// The notice's turn/start is saved before it is written, and
			// the first message's turn/start is already written: its answer
			// names the notice's saved request, once that one is written.
			var start int64
			h.eventually("notice started", func() bool {
				primary := h.stored().View(Primary)
				open := primary.openNotice("notice-1")
				if open != nil && open.SentMethod == "turn/start" {
					start = open.SentRPC
				}
				return start != 0
			})
			h.eventually("notice start written", func() bool {
				for _, input := range inputsWithMethod(t, h.executions.process(id), "turn/start") {
					if int64(input["id"].(float64)) == start {
						return true
					}
				}
				return false
			})
			o, err := h.cancel("c1", Primary, "")
			if err != nil || o.State != OperationRequested {
				t.Fatalf("cancel = %+v %v", o, err)
			}
			if restart {
				h.restart()
				h.attached(Primary)
			}
			for range 3 {
				h.tick(blockedProbeMax)
			}
			if got := h.interrupts(); len(got) != 0 || h.operationNow(o.ID).State != OperationRequested {
				t.Fatalf("interrupted %v beside a start in flight (%s)", got, h.operationNow(o.ID).State)
			}
			h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-B","status":"inProgress"}}}`+"\n", start))
			h.eventually("noop", func() bool {
				h.tick(blockedProbeMax)
				return h.operationNow(o.ID).State == OperationNoop
			})
			if got, reason := h.interrupts(), h.operationNow(o.ID).StateReason; len(got) != 0 || reason == nil || *reason != "target_ended" {
				t.Fatalf("interrupted %v, reason %v", got, reason)
			}
		})
	}
}

// A cancel whose sent save failed keeps its write in
// this Manager; a stream reconnect meanwhile (the turn is not known for a
// while) is no proof that the target ended: once the backlog is read again
// and the target still runs, the interrupt is written for it.
func TestCancelWriteWaitsForCatchUpAfterAFailedSave(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdTurns(Primary)
	target := h.runningTurn("k0", "first")
	// Every save that holds the sent cancel fails until the stream is
	// reconnecting (holding, both read under the repository's lock): a
	// retry of the failed save that ran before (housekeeping, another
	// command) would write the interrupt while the turn is still known,
	// which is right, and this test is about the reconnect.
	failed, holding := false, true
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			if holding && len(p.Operations) == 1 && p.Operations[0].State == OperationSent {
				failed = true
				return true
			}
			return false
		}
	})
	o, err := h.cancel("c1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("sent save failed", func() bool {
		h.repo.mu.Lock()
		defer h.repo.mu.Unlock()
		return failed
	})
	generation := h.snapshot().View(Primary).Generation
	h.onRunner(func(r *runner) { r.streamState(Primary, generation, StreamReconnecting, "") })
	h.fault(func(*memoryRepository, *fakeExecutions) { holding = false })
	h.tick(0) // the retried save runs the held write: the turn is not known now
	if state := h.operationNow(o.ID).State; state != OperationSent || len(h.interrupts()) != 0 {
		t.Fatalf("state %s, interrupts %v while the turn is not known", state, h.interrupts())
	}
	h.onRunner(func(r *runner) { r.streamState(Primary, generation, StreamAttached, "") })
	h.eventually("completed", func() bool { return h.operationNow(o.ID).State == OperationCompleted })
	if got := h.interrupts(); !slices.Equal(got, []string{target}) {
		t.Fatalf("interrupts %v", got)
	}
}

// An error answer to an interrupt does not prove that
// it did nothing (neither JSON-RPC nor the CLI promises that): the input
// stays held until the target's end, also after a restart, then the cancel
// is unknown; the answer and the end are shown with it.
func TestErrorAnswerToACancelHoldsUntilTheTargetEnds(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			target := h.runningTurn("k0", "first")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.refuse = map[string]map[string]any{"turn/interrupt": {"code": -32603, "message": "internal error"}}
			})
			o, err := h.cancel("c1", Primary, "")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("error stored", func() bool {
				stored := storedOperation(h.stored(), o.ID)
				return stored != nil && stored.Answer != nil && stored.Answer.Outcome == answerError
			})
			after, _ := h.send("k1", Primary, "after the cancel")
			if restart {
				h.restart()
				h.attached(Primary)
			}
			h.tick(blockedProbeMax)
			if writes := h.writesOf(id, "after the cancel"); writes != 0 || h.operationNow(o.ID).State != OperationSent {
				t.Fatalf("an error answer released the input: %d writes, %s", writes, h.operationNow(o.ID).State)
			}
			h.executions.mu.Lock()
			h.executions.processes[id].turn = "" // the turn ends: interrupted, as the error left it to be seen
			h.executions.pushLocked(h.executions.processes[id], "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"`+target+`","status":"interrupted"}}}`+"\n")
			h.executions.broadcastLocked()
			h.executions.mu.Unlock()
			h.eventually("unknown", func() bool { return h.operationNow(o.ID).State == OperationUnknown })
			done := h.operationNow(o.ID)
			if done.StateReason == nil || *done.StateReason != "error_answer" || done.Answer.Code != -32603 || done.TargetEnd == nil || done.TargetEnd.Status != "interrupted" {
				t.Fatalf("operation = %+v", done)
			}
			h.eventually("next message delivered", func() bool { return h.message(after.ID).State == MessageDelivered })
			wire, _ := json.Marshal(done)
			for _, field := range []string{`"answer":{"outcome":"error","code":-32603,"message":"internal error"`, `"target_end":{"status":"interrupted","native":true`} {
				if !strings.Contains(string(wire), field) {
					t.Fatalf("the operation's view %s lacks %s", wire, field)
				}
			}
			if strings.Contains(string(wire), "rpc_id") || strings.Contains(string(wire), "execution_id") {
				t.Fatalf("the view shows the request: %s", wire)
			}
			events := h.eventsOf(EventOperationState)
			last := events[len(events)-1].Data
			if last["answer"] != answerError || last["target_end"] == nil {
				t.Fatalf("operation.state = %v", last)
			}
		})
	}
}

// A participant whose start a previous Manager did not
// finish may own a process V1 does not follow yet: a cancel is 503
// turn_unknown then, not a noop. Without a process it is a noop.
func TestCancelBesideAnUnresolvedStartIsUnknown(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.onRunner(func(r *runner) {
		r.live[Primary.index()] = nil
		r.halfStarts[Primary.index()] = true
		r.conv.Participant(Primary).State = AgentStarting
	})
	if _, err := h.cancel("c1", Primary, ""); !errors.Is(err, ErrTurnUnknown) {
		t.Fatalf("cancel beside an unresolved start = %v", err)
	}
	h.onRunner(func(r *runner) {
		r.halfStarts[Primary.index()] = false
		r.conv.Participant(Primary).State = AgentIdle
	})
	if o, err := h.cancel("c2", Primary, ""); err != nil || o.State != OperationNoop {
		t.Fatalf("cancel without a process = %+v %v", o, err)
	}
}

// An interrupt is written only once the save that marks
// its cancel sent (with the request it reserves) is stored: while that save
// keeps failing, a reattach or a pump does not write it, and a restart
// meanwhile writes it once, from the stored requested state.
func TestCancelIsNotWrittenBeforeItsSentSaveIsStored(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			h.holdTurns(Primary)
			target := h.runningTurn("k0", "first")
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
			if stored := storedOperation(h.stored(), o.ID); stored == nil || stored.State != OperationRequested {
				t.Fatalf("stored = %+v", stored)
			}
			generation := h.snapshot().View(Primary).Generation
			h.onRunner(func(r *runner) { r.streamState(Primary, generation, StreamReconnecting, "") })
			h.onRunner(func(r *runner) { r.streamState(Primary, generation, StreamAttached, "") })
			h.onRunner(func(r *runner) { r.pump(Primary) })
			h.tick(time.Minute)
			if got := h.interrupts(); len(got) != 0 {
				t.Fatalf("interrupted %v before the sent save was stored", got)
			}
			// The store accepts the sent save again. Across a restart it does
			// so before the new Manager starts: it begins from the stored
			// request and never meets the refusal, whose retry would wait
			// for the housekeeping tick.
			clear := func() { h.fault(func(m *memoryRepository, _ *fakeExecutions) { failing = false }) }
			if restart {
				h.restartAfter(clear)
			} else {
				clear()
			}
			if restart {
				h.attached(Primary)
			}
			h.eventually("completed", func() bool {
				h.tick(time.Minute)
				return h.operationNow(o.ID).State == OperationCompleted
			})
			if got := h.interrupts(); !slices.Equal(got, []string{target}) {
				t.Fatalf("interrupts %v", got)
			}
		})
	}
}

func (h *harness) completeTurn(id string) {
	h.executions.mu.Lock()
	h.executions.completeTurnLocked(h.executions.processes[id])
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
}

// An interrupt message is never written into the
// turn it interrupts: when its cancel fails (the runtime wrote none of the
// interrupt) it waits for that turn's own end, also when it joined a cancel
// opened before it, and goes then, to a new turn.
func TestInterruptMessageNeverEntersTheTurnItInterrupts(t *testing.T) {
	for _, c := range []struct{ joined, restart bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprintf("joined=%v/restart=%v", c.joined, c.restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			target := h.runningTurn("k0", "first")
			var cancel Operation
			if c.joined {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/interrupt": true} })
				opened, err := h.cancel("c1", Primary, "")
				if err != nil {
					t.Fatal(err)
				}
				cancel = opened
				h.eventually("sent", func() bool { return h.operationNow(cancel.ID).State == OperationSent })
			} else {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.refuseWrite = func(data []byte) bool { return bytes.Contains(data, []byte("turn/interrupt")) }
				})
			}
			m, err := h.sendInterrupt("k1", Primary, "stop and do this")
			if err != nil {
				t.Fatal(err)
			}
			if entry := storedEntry(h.stored(), m.ID); entry == nil || entry.AfterTurn != target {
				t.Fatalf("entry = %+v, want it to wait out %s", entry, target)
			}
			if c.joined {
				// The cancel it joined ends without the target's end.
				h.onRunner(func(r *runner) { r.batch(func() { r.setOperationState(cancel.ID, OperationFailed, "input_refused") }) })
			} else {
				h.eventually("cancel failed", func() bool {
					for _, o := range h.snapshot().FinishedOperations {
						if o.MessageID == m.ID {
							cancel = o
						}
					}
					return cancel.ID != "" && cancel.State == OperationFailed
				})
			}
			behind, err := h.send("k2", Primary, "an ordinary message behind it")
			if err != nil {
				t.Fatal(err)
			}
			if c.restart {
				h.restart()
				h.attached(Primary)
			}
			for range 3 {
				h.tick(blockedProbeMax)
			}
			for _, text := range []string{"stop and do this", "an ordinary message behind it"} {
				if writes := h.writesOf(id, text); writes != 0 {
					t.Fatalf("%q was written %d times into the turn the interrupt message waits out", text, writes)
				}
			}
			h.completeTurn(id)
			h.eventually("delivered", func() bool {
				return h.message(m.ID).State == MessageDelivered && h.message(behind.ID).State == MessageDelivered
			})
			if turn := h.message(m.ID).TurnID; turn == nil || *turn == target {
				t.Fatalf("delivered into %v", turn)
			}
			var order []any
			for _, event := range h.eventsOf(EventMessageDelivered) {
				if id := event.Data["message_id"]; id == m.ID || id == behind.ID {
					order = append(order, id)
				}
			}
			if !slices.Equal(order, []any{m.ID, behind.ID}) {
				t.Fatalf("delivered in the order %v, want the interrupt message first", order)
			}
		})
	}
}

// The provider's end of the turn it named active while
// another one was open settles both, also after a restart: the open one
// ended unseen, no turn runs, and the participant is no longer unknown.
func TestEndOfTheNamedTurnSettlesIt(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			observed := h.runningTurn("k0", "first")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/steer": true} })
			steer := h.steerNotice(id)
			h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"expected active turn id `+"`%s`"+` but found `+"`turn-B`"+`"}}`+"\n", steer, observed))
			h.eventually("named turn stored", func() bool { return h.stored().View(Primary).PendingTurn == "turn-B" })
			if restart {
				h.restart()
				h.attached(Primary)
			}
			h.executions.mu.Lock()
			h.executions.processes[id].turn = ""
			h.executions.mu.Unlock()
			h.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-B","status":"completed"}}}`+"\n")
			h.eventually("settled", func() bool {
				stored := h.stored().View(Primary)
				return stored.PendingTurn == "" && stored.State == AgentReady && stored.TurnID == ""
			})
			if o, err := h.cancel("c1", Primary, ""); err != nil || o.State != OperationNoop {
				t.Fatalf("cancel = %+v %v", o, err)
			}
			turns := h.eventsOf(EventAgentTurn)
			last := turns[len(turns)-1]
			if last.TurnID != observed || last.Data["status"] != "unknown" || last.Data["reason"] != "end_not_observed" {
				t.Fatalf("the open turn ended %+v", last)
			}
		})
	}
}

// A notice's turn/start whose write had an unknown
// outcome (no answer will name it) still holds a cancel: by its saved
// request, until its process ends; the cancel is a noop then.
func TestCancelWaitsForANoticeStartOfUnknownOutcome(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	h.runningTurn("k0", "first")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.silent = map[string]bool{"turn/steer": true, "turn/start": true}
		f.ambiguousWrite = func(data []byte) bool {
			return bytes.Contains(data, []byte(`"turn/start"`)) && bytes.Contains(data, []byte("notice text"))
		}
	})
	steer := h.steerNotice(id)
	h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"no active turn to steer"}}`+"\n", steer))
	h.eventually("notice start of unknown outcome", func() bool {
		primary := h.stored().View(Primary)
		open := primary.openNotice("notice-1")
		return open != nil && open.SentMethod == "turn/start" && h.writesOf(id, "notice text") == 2
	})
	inFlight := true
	h.onRunner(func(r *runner) { inFlight = len(r.live[Primary.index()].rpc) != 0 })
	if inFlight {
		t.Fatal("the request of unknown outcome is still in memory: the test does not reach the saved request")
	}
	o, err := h.cancel("c1", Primary, "")
	if err != nil || o.State != OperationRequested {
		t.Fatalf("cancel = %+v %v", o, err)
	}
	for range 3 {
		h.tick(blockedProbeMax)
	}
	if got := h.interrupts(); len(got) != 0 {
		t.Fatalf("interrupted %v beside a start of unknown outcome", got)
	}
	h.executions.end(id, 1)
	h.eventually("noop", func() bool { return h.operationNow(o.ID).State == OperationNoop })
}
