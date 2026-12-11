package conversation

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (h *harness) droppedWith(id, reason string) int {
	return h.countEvents(func(e Event) bool {
		return e.Type == EventMessageDropped && e.Data["message_id"] == id && e.Data["reason"] == reason
	})
}

func isReason(m Message, reason string) bool { return m.StateReason != nil && *m.StateReason == reason }

// While a sandbox recovers, its participant waits as before. Once automatic
// recovery of the sandbox stops, nothing will take the start: messages
// known not to have been written fail with sandbox_recovery_required, with
// no new user input needed, and a new message gets that outcome at once.
// A message that may have been written keeps its own outcome (unknown) and
// is never written again.
func TestRecoveryRequiredFailsWhatWasNeverWritten(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first := h.executionOf(Primary)
	inFlight, err := h.send(freshKey(), Primary, "written to the process before it ended")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.messageState(inFlight.ID) == MessageSending })
	h.setRecovery(session.RecoveryRecovering)
	h.executions.end(first, 1)
	h.eventually("waiting", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.Wait != nil && stored.Wait.Cause == waitSandbox
	})
	if got := h.message(inFlight.ID); got.State != MessageUnknown {
		t.Fatalf("a possibly written message: %s", got.State)
	}
	queued, err := h.send(freshKey(), Primary, "accepted while the sandbox recovers")
	if err != nil || queued.State != MessageAccepted {
		t.Fatalf("while recovering: %+v %v", queued, err)
	}

	h.setRecovery(session.RecoveryRequired)
	h.housekeep(1)
	h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
	if got := h.message(queued.ID); !isReason(got, reasonRecoveryRequired) || got.FinishedAt == nil || h.droppedWith(queued.ID, reasonRecoveryRequired) != 1 {
		t.Fatalf("queued message: %+v", got)
	}
	stored := h.storedParticipant(Primary)
	if stored.State != AgentUnavailable || stored.StateReason != reasonRecoveryRequired || stored.Wait != nil {
		t.Fatalf("participant: %+v", stored)
	}
	if got := h.message(inFlight.ID); got.State != MessageUnknown {
		t.Fatalf("the unknown outcome changed: %s", got.State)
	}

	key := freshKey()
	next, err := h.send(key, Primary, "sent after recovery stopped")
	if err != nil || next.State != MessageFailed || !isReason(next, reasonRecoveryRequired) {
		t.Fatalf("new message: %+v %v", next, err)
	}
	if got := h.message(next.ID); got.State != MessageFailed || h.droppedWith(next.ID, reasonRecoveryRequired) != 1 {
		t.Fatalf("stored new message: %+v", got)
	}
	again, err := h.send(key, Primary, "sent after recovery stopped")
	if err != nil || again.ID != next.ID || again.State != MessageFailed {
		t.Fatalf("repeat of the key: %+v %v", again, err)
	}
	// Nothing was written to any process meanwhile.
	if len(h.executions.order) != 1 {
		t.Fatalf("executions=%v", h.executions.order)
	}

	// The sandbox recovers later (a new Manager): a repeat of the key still
	// answers its outcome, and only a new message is delivered.
	h.restartAfter(func() { h.setRecovery("") })
	if again, err := h.send(key, Primary, "sent after recovery stopped"); err != nil || again.State != MessageFailed {
		t.Fatalf("repeat after recovery: %+v %v", again, err)
	}
	fresh, err := h.send(freshKey(), Primary, "after the sandbox recovered")
	if err != nil || fresh.State == MessageFailed {
		t.Fatalf("after recovery: %+v %v", fresh, err)
	}
	h.eventually("restarted", func() bool { return len(h.executions.order) == 2 })
	h.eventually("written after recovery", func() bool { return h.messageState(fresh.ID) == MessageSending })
	for _, id := range []string{inFlight.ID, queued.ID, next.ID} {
		if h.countEvents(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == id }) != 0 {
			t.Fatalf("%s was delivered", id)
		}
	}
}

// After a Manager restart the next runner applies the same outcome to what
// waits, without a new message.
func TestRecoveryRequiredAfterAManagerRestart(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.setRecovery(session.RecoveryRecovering)
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
	queued, err := h.send(freshKey(), Primary, "accepted while waiting")
	if err != nil {
		t.Fatal(err)
	}
	h.restartAfter(func() { h.setRecovery(session.RecoveryRequired) })
	h.housekeep(1)
	h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
	if got := h.message(queued.ID); !isReason(got, reasonRecoveryRequired) {
		t.Fatalf("message: %+v", got)
	}
}

// The admission's verdict (the sandbox read as required) is answered only
// once its failed outcome is stored: a store that cannot confirm it answers
// unconfirmed, never an outcome it did not store, and the repeat of the
// key once the store works answers the stored failed outcome with one
// message.dropped.
func TestRecoveryRequiredOutcomeIsAnsweredOnlyOnceStored(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.setRecovery(session.RecoveryRequired)
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unavailable", func() bool { return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	executions := len(h.executions.order)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplaces = 1 << 20 })
	reads := h.sandboxReads()
	key := freshKey()
	request := SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: key, To: Primary, Text: "outcome not stored"}
	if _, err := h.service.SendMessage(context.Background(), request); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("err=%v", err)
	}
	if h.sandboxReads() == reads || len(h.executions.order) != executions {
		t.Fatalf("not decided by the admission's read: reads %d->%d executions %v", reads, h.sandboxReads(), h.executions.order)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplaces = 0 })
	again, err := h.service.SendMessage(context.Background(), request)
	if err != nil || again.State != MessageFailed || !isReason(again, reasonRecoveryRequired) {
		t.Fatalf("repeat once stored: %+v %v", again, err)
	}
	if n := h.droppedWith(again.ID, reasonRecoveryRequired); n != 1 {
		t.Fatalf("%d message.dropped", n)
	}
}

// setRecovery puts the sandbox in state: its recovery as the session
// service reports it, and the answer Create gives.
func (h *harness) setRecovery(state string) {
	h.t.Helper()
	h.sandboxes.mu.Lock()
	switch state {
	case "":
		h.sandboxes.recovery = nil
	default:
		h.sandboxes.recovery = &session.RecoveryLifecycle{State: state, Trigger: "container_stopped", ReasonCode: session.RecoveryStartFailed}
	}
	h.sandboxes.mu.Unlock()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		switch state {
		case session.RecoveryRequired:
			f.createRefusal = execution.ErrSandboxRecoveryRequired
		case session.RecoveryRecovering:
			f.createRefusal = execution.ErrSandboxNotReady
		default:
			f.createRefusal = nil
		}
	})
}

// Messages wait behind a process that ended but whose resources the runtime
// cannot confirm released (Retiring): no Create runs for them. Once the
// sandbox's recovery stopped, they fail without a new message, a message
// that may have been written stays unknown, a new one fails at once, and
// no execution is created.
func TestRecoveryRequiredReachesMessagesBehindARetiringProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first := h.executionOf(Primary)
	inFlight, err := h.send(freshKey(), Primary, "written before the process ended")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.messageState(inFlight.ID) == MessageSending })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
	h.setRecovery(session.RecoveryRecovering)
	h.executions.end(first, 1)
	h.eventually("retiring", func() bool { return slices.Contains(h.storedParticipant(Primary).Retiring, first) })
	waiting, err := h.send(freshKey(), Primary, "behind the retiring process")
	if err != nil || waiting.State != MessageAccepted {
		t.Fatalf("while recovering: %+v %v", waiting, err)
	}
	h.housekeep(1)
	if got := h.message(waiting.ID); got.State != MessageAccepted {
		t.Fatalf("a recovering sandbox failed a waiting message: %s", got.State)
	}

	h.setRecovery(session.RecoveryRequired)
	h.housekeep(1)
	h.eventually("failed", func() bool { return h.messageState(waiting.ID) == MessageFailed })
	if got := h.message(waiting.ID); !isReason(got, reasonRecoveryRequired) || h.droppedWith(waiting.ID, reasonRecoveryRequired) != 1 {
		t.Fatalf("waiting message: %+v", got)
	}
	if got := h.message(inFlight.ID); got.State != MessageUnknown {
		t.Fatalf("a possibly written message: %s", got.State)
	}
	stored := h.storedParticipant(Primary)
	if stored.State != AgentUnavailable || stored.StateReason != reasonRecoveryRequired || !slices.Contains(stored.Retiring, first) {
		t.Fatalf("participant: %+v", stored)
	}
	fresh, err := h.send(freshKey(), Primary, "after recovery stopped")
	if err != nil || fresh.State != MessageFailed || !isReason(fresh, reasonRecoveryRequired) {
		t.Fatalf("new message: %+v %v", fresh, err)
	}
	h.housekeep(2)
	if len(h.executions.order) != 1 {
		t.Fatalf("executions=%v", h.executions.order)
	}
}

// A Create refused because the sandbox's recovery stopped, before a new
// Manager began its new bounded cycle; the sandbox then recovers in the same
// Manager. A message with a new key is delivered the ordinary way, without
// a runner restart; a repeat of the key that failed answers that outcome.
func TestRecoveryRequiredEndsWhenTheSandboxRecoversInTheSameManager(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.setRecovery(session.RecoveryRequired)
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unavailable", func() bool { return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	key := freshKey()
	failed, err := h.send(key, Primary, "while recovery is stopped")
	if err != nil || failed.State != MessageFailed {
		t.Fatalf("while required: %+v %v", failed, err)
	}

	h.setRecovery("")
	fresh, err := h.send(freshKey(), Primary, "after the sandbox recovered")
	if err != nil || fresh.State == MessageFailed {
		t.Fatalf("after recovery: %+v %v", fresh, err)
	}
	h.eventually("delivered", func() bool {
		return h.countEvents(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == fresh.ID }) == 1
	})
	if again, err := h.send(key, Primary, "while recovery is stopped"); err != nil || again.ID != failed.ID || again.State != MessageFailed {
		t.Fatalf("repeat of the failed key: %+v %v", again, err)
	}
}

// An unreadable sandbox decides nothing: a new message is accepted, not
// failed, and nothing that waits fails for it.
func TestRecoveryRequiredIsNotAssumedFromAnUnreadableSandbox(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.setRecovery(session.RecoveryRequired)
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unavailable", func() bool { return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	h.sandboxes.mu.Lock()
	h.sandboxes.getErr = errors.New("session store unavailable")
	h.sandboxes.mu.Unlock()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
	sent, err := h.send(freshKey(), Primary, "while the sandbox cannot be read")
	if err != nil || sent.State == MessageFailed {
		t.Fatalf("an unreadable sandbox failed a message: %+v %v", sent, err)
	}
	h.housekeep(2)
	if got := h.message(sent.ID); got.State == MessageFailed {
		t.Fatalf("failed without a verdict: %+v", got)
	}
}

// A start of unknown outcome stays owned when the sandbox's recovery stops:
// a refused replay proves nothing about the earlier Create. Its state and
// its wait (start_unresolved) stay; what it is owed and what comes new fail
// with sandbox_recovery_required, each with one message.dropped, and no
// status says the participant is unavailable. Once the sandbox recovers,
// the replay resolves the start and a new message is delivered.
func TestRecoveryRequiredBesideAnUnresolvedStart(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.createRefusal = errors.New("output budget: lock timeout")
	})
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unresolved", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitUnresolved })
	owed, err := h.send(freshKey(), Primary, "owed to the unresolved start")
	if err != nil || owed.State != MessageAccepted {
		t.Fatalf("owed: %+v %v", owed, err)
	}
	before := h.storedParticipant(Primary)

	h.setRecovery(session.RecoveryRequired)
	h.housekeep(1)
	h.eventually("failed", func() bool { return h.messageState(owed.ID) == MessageFailed })
	fresh, err := h.send(freshKey(), Primary, "new while recovery is stopped")
	if err != nil || fresh.State != MessageFailed {
		t.Fatalf("new: %+v %v", fresh, err)
	}
	h.housekeep(2)
	for _, id := range []string{owed.ID, fresh.ID} {
		if h.droppedWith(id, reasonRecoveryRequired) != 1 {
			t.Fatalf("%s: dropped events\n%s", id, h.describeEvents())
		}
	}
	stored := h.storedParticipant(Primary)
	if stored.State != before.State || stored.Wait == nil || stored.Wait.Cause != waitUnresolved || len(stored.StartArgv) == 0 || len(h.executions.order) != 1 {
		t.Fatalf("the unresolved start changed: %+v, executions %v", stored, h.executions.order)
	}
	if n := h.countEvents(func(e Event) bool { return e.Type == EventAgentStatus && e.Data["state"] == string(AgentUnavailable) }); n != 0 {
		t.Fatalf("published as unavailable:\n%s", h.describeEvents())
	}

	h.setRecovery("")
	h.housekeep(1)
	h.eventually("resolved", func() bool { return h.storedParticipant(Primary).Wait == nil })
	next, err := h.send(freshKey(), Primary, "after the sandbox recovered")
	if err != nil || next.State == MessageFailed {
		t.Fatalf("after recovery: %+v %v", next, err)
	}
	h.eventually("delivered", func() bool { return h.deliveredMessage(next.ID) == 1 })
}

// completedTurns counts role's turns published as completed with status.
func (h *harness) completedTurnsOf(role Role, status string) int {
	return h.countEvents(func(e Event) bool {
		return e.Type == EventAgentTurn && e.Role == role && e.Data["phase"] == "completed" && e.Data["status"] == status
	})
}

func (h *harness) statusesWith(role Role, state AgentState, reason string) int {
	return h.countEvents(func(e Event) bool {
		return e.Type == EventAgentStatus && e.Role == role && e.Data["state"] == string(state) && e.Data["reason"] == reason
	})
}

// waitBehindRefusedStart ends role's process and makes its restart wait for
// a recovering sandbox, with one message accepted behind it.
func (h *harness) waitBehindRefusedStart(role Role) Message {
	h.t.Helper()
	h.setRecovery(session.RecoveryRecovering)
	h.executions.end(h.executionOf(role), 1)
	h.eventually("waiting", func() bool { w := h.storedParticipant(role).Wait; return w != nil && w.Cause == waitSandbox })
	queued, err := h.send(freshKey(), role, "behind the refused start")
	if err != nil || queued.State != MessageAccepted {
		h.t.Fatalf("queued: %+v %v", queued, err)
	}
	return queued
}

// A recovery verdict proves no process ended. The primary has written a
// message to its process (sending) whose end was not read; the peer waits
// for the sandbox. The verdict, read by housekeeping, fails what the peer
// was owed; the primary keeps its execution across a Manager restart, its
// end is read there, the written message gets one outcome and is never
// written again, and after the sandbox recovers a new message is delivered.
func TestRecoveryRequiredKeepsAnExecutionWhoseEndWasNotRead(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	h.holdCodexStarts()
	primary := h.executionOf(Primary)
	sending, err := h.send(freshKey(), Primary, "written before the verdict")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("sending", func() bool { return h.messageState(sending.ID) == MessageSending })
	queued := h.waitBehindRefusedStart(Peer)

	h.setRecovery(session.RecoveryRequired)
	h.housekeep(1)
	h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
	stored := h.storedParticipant(Primary)
	if stored.State == AgentUnavailable || stored.ExecutionID != primary || stored.ProcessEnded {
		t.Fatalf("the verdict took the primary's execution: %+v", stored)
	}
	if got := h.storedParticipant(Peer); got.State != AgentUnavailable || got.StateReason != reasonRecoveryRequired || len(got.StartArgv) != 0 {
		t.Fatalf("peer: %+v", got)
	}

	h.restart()
	h.housekeep(1)
	if got := h.storedParticipant(Primary); got.State == AgentUnavailable || got.ExecutionID != primary {
		t.Fatalf("after the restart: %+v", got)
	}
	h.executions.end(primary, 1)
	h.eventually("its end read", func() bool { return h.messageState(sending.ID) == MessageUnknown })
	h.eventually("unavailable once its start is refused", func() bool {
		return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired
	})

	h.setRecovery("")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
	fresh, err := h.send(freshKey(), Primary, "after the sandbox recovered")
	if err != nil || fresh.State == MessageFailed {
		t.Fatalf("after recovery: %+v %v", fresh, err)
	}
	h.eventually("delivered", func() bool { return h.deliveredMessage(fresh.ID) == 1 })
	if h.messageState(sending.ID) != MessageUnknown {
		t.Fatalf("the written message changed: %s", h.messageState(sending.ID))
	}
	written := 0
	for _, id := range h.executions.order {
		written += h.inputsWith(id, "written before the verdict")
	}
	if written != 1 {
		t.Fatalf("the written message was written %d times", written)
	}
}

// The peer's turn runs in its process when the verdict comes. A late result
// closes that turn; a conversation stop cancels the process it still owns.
func TestRecoveryRequiredLeavesARunningTurnToItsProcess(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "late-result", true: "stop"}[stop], func(t *testing.T) {
			h := newHarness(t, "claude", "claude")
			peer := h.holdTurns(Peer)
			if _, err := h.send(freshKey(), Peer, "long task"); err != nil {
				t.Fatal(err)
			}
			h.eventually("working", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
			queued := h.waitBehindRefusedStart(Primary)
			h.setRecovery(session.RecoveryRequired)
			h.housekeep(1)
			h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
			if got := h.storedParticipant(Peer); got.State != AgentWorking || got.ExecutionID != peer {
				t.Fatalf("peer: %+v", got)
			}
			if !stop {
				h.releaseClaudeTurn(peer)
				h.eventually("turn completed", func() bool { return h.completedTurnsOf(Peer, "completed") == 1 })
				if got := h.storedParticipant(Peer); got.State != AgentReady {
					t.Fatalf("peer after its result: %+v", got)
				}
				return
			}
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
			if !slices.Contains(h.executions.cancels, peer) || h.completedTurnsOf(Peer, "interrupted") != 1 {
				t.Fatalf("cancels %v, turns:\n%s", h.executions.cancels, h.describeEvents())
			}
		})
	}
}

// A process being ended (idle) when the verdict comes ends as usual: the
// participant is not made unavailable while its end is pending, and no
// status flips back and forth.
func TestRecoveryRequiredWaitsForAnEndingProcess(t *testing.T) {
	h := newHarness(t, "claude", "claude")
	peer := h.executionOf(Peer)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })

	h.eventually("ending", func() bool {
		h.tick(time.Hour)
		e := h.storedParticipant(Peer).Ending
		return e != nil && e.Action == endIdle
	})

	queued, err := h.send(freshKey(), Peer, "behind the ending")
	if err != nil || queued.State != MessageAccepted {
		t.Fatalf("queued: %+v %v", queued, err)
	}
	h.setRecovery(session.RecoveryRequired)
	h.housekeep(2)
	h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
	if got := h.storedParticipant(Peer); got.Ending == nil || got.State == AgentUnavailable {
		t.Fatalf("peer while ending: %+v", got)
	}
	h.executions.end(peer, 143)
	h.eventually("ended", func() bool { return h.storedParticipant(Peer).Ending == nil })
	h.housekeep(3)
	if n := h.statusesWith(Peer, AgentUnavailable, reasonRecoveryRequired); n > 1 {
		t.Fatalf("%d unavailable statuses:\n%s", n, h.describeEvents())
	}
	if n := h.statusesWith(Peer, AgentIdle, "inactivity"); n != 1 {
		t.Fatalf("%d idle statuses:\n%s", n, h.describeEvents())
	}
}

// A start the sandbox refused stored nothing: once the verdict is read by
// housekeeping, its intent ends with the saved state. After a Manager
// restart nothing replays it as a start of unknown outcome: a recovered
// sandbox gets no Create and no cancellation, and with the verdict still
// standing no unresolved start holds up a stop.
func TestRecoveryRequiredEndsTheIntentOfARefusedStart(t *testing.T) {
	for _, state := range []string{"", session.RecoveryRequired} {
		t.Run(map[string]string{"": "recovered", session.RecoveryRequired: "still-required"}[state], func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			queued := h.waitBehindRefusedStart(Primary)
			h.setRecovery(session.RecoveryRequired)
			h.housekeep(1)
			h.eventually("failed", func() bool { return h.messageState(queued.ID) == MessageFailed })
			if got := h.storedParticipant(Primary); len(got.StartArgv) != 0 || got.Wait != nil || got.State != AgentUnavailable {
				t.Fatalf("participant: %+v", got)
			}
			executions := len(h.executions.order)
			h.restartAfter(func() { h.setRecovery(state) })
			h.housekeep(3)
			var halfStart bool
			h.onRunner(func(r *runner) { halfStart = r.halfStarts[Primary.index()] })
			if got := h.storedParticipant(Primary); halfStart || got.Wait != nil || len(h.executions.order) != executions || len(h.executions.cancels) != 0 {
				t.Fatalf("replayed: half-start %v, participant %+v, executions %v, cancels %v", halfStart, got, h.executions.order, h.executions.cancels)
			}
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
		})
	}
}

// The verdict a participant's state stored is known to a new Manager at the
// admission of its first message, before any housekeeping: a sandbox still
// required answers with the stored failed outcome (the retired process
// stays owned), a recovered one takes the message, an unreadable one
// decides nothing, and a repeat of an earlier key answers its outcome.
func TestRecoveryRequiredStoredIsKnownAfterAManagerRestart(t *testing.T) {
	for _, c := range []struct {
		name   string
		state  string
		getErr error
		failed bool
	}{
		{"still-required", session.RecoveryRequired, nil, true},
		{"recovered", "", nil, false},
		{"unreadable", session.RecoveryRequired, errors.New("session store unavailable"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			first := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
			h.setRecovery(session.RecoveryRequired)
			h.executions.end(first, 1)
			h.eventually("retiring", func() bool { return slices.Contains(h.storedParticipant(Primary).Retiring, first) })
			key := freshKey()
			earlier, err := h.send(key, Primary, "before the restart")
			if err != nil {
				t.Fatal(err)
			}
			h.housekeep(1)
			h.eventually("unavailable", func() bool { return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
			if got := h.message(earlier.ID); got.State != MessageFailed {
				t.Fatalf("earlier: %+v", got)
			}
			h.restartAfter(func() {
				h.setRecovery(c.state)
				h.sandboxes.mu.Lock()
				h.sandboxes.getErr = c.getErr
				h.sandboxes.mu.Unlock()
				if c.getErr != nil {
					h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
				}
			})
			sent, err := h.send(freshKey(), Primary, "first after the restart")
			if err != nil || (sent.State == MessageFailed) != c.failed {
				t.Fatalf("first message: %+v %v", sent, err)
			}
			if c.failed && (!isReason(sent, reasonRecoveryRequired) || h.droppedWith(sent.ID, reasonRecoveryRequired) != 1 || h.message(sent.ID).State != MessageFailed) {
				t.Fatalf("outcome: %+v", sent)
			}
			if !slices.Contains(h.storedParticipant(Primary).Retiring, first) {
				t.Fatalf("the retired process was dropped: %+v", h.storedParticipant(Primary))
			}
			if again, err := h.send(key, Primary, "before the restart"); err != nil || again.ID != earlier.ID || again.State != MessageFailed {
				t.Fatalf("repeat: %+v %v", again, err)
			}
		})
	}
}

func (h *harness) sandboxReads() int {
	h.sandboxes.mu.Lock()
	defer h.sandboxes.mu.Unlock()
	return h.sandboxes.gets
}

// A pair whose sandbox recovers after both participants were made
// unavailable by the verdict (learned from a refused start or by
// housekeeping): the first message after the recovery reads the sandbox
// once and takes the ordinary path; the partner that owns nothing is idle
// again (sandbox_recovered), so a message from its partner starts it, and
// later admissions do not read the sandbox again.
func TestRecoveryRequiredEndsForBothParticipantsOnceTheSandboxRecovers(t *testing.T) {
	for _, viaHousekeeping := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused-start", true: "housekeeping"}[viaHousekeeping], func(t *testing.T) {
			h := newHarness(t, "claude", "claude")
			if viaHousekeeping {
				for _, role := range []Role{Primary, Peer} {
					h.waitBehindRefusedStart(role)
				}
				h.setRecovery(session.RecoveryRequired)
				h.housekeep(1)
			} else {
				h.setRecovery(session.RecoveryRequired)
				for _, role := range []Role{Primary, Peer} {
					h.executions.end(h.executionOf(role), 1)
				}
			}
			for _, role := range []Role{Primary, Peer} {
				h.eventually("unavailable", func() bool { return h.storedParticipant(role).StateReason == reasonRecoveryRequired })
			}

			h.setRecovery("")
			reads := h.sandboxReads()
			first, err := h.send(freshKey(), Primary, "after the sandbox recovered")
			if err != nil || first.State == MessageFailed {
				t.Fatalf("first message: %+v %v", first, err)
			}
			if n := h.sandboxReads() - reads; n != 1 {
				t.Fatalf("%d sandbox reads at the first admission", n)
			}
			if got := h.storedParticipant(Peer); got.State != AgentIdle || got.StateReason != reasonSandboxRecovered {
				t.Fatalf("peer after the recovery: %+v", got)
			}
			h.eventually("delivered", func() bool { return h.deliveredMessage(first.ID) == 1 })
			h.attached(Primary)
			partner := h.partnerMessage("request-1", "for the peer after the recovery")
			h.eventually("peer started and delivered", func() bool { return h.deliveredMessage(partner) == 1 })
			reads = h.sandboxReads()
			for range 3 {
				if _, err := h.send(freshKey(), Primary, "later"); err != nil {
					t.Fatal(err)
				}
			}
			h.housekeep(2)
			if n := h.sandboxReads() - reads; n != 0 {
				t.Fatalf("%d sandbox reads after the verdict ended", n)
			}
		})
	}
}

// A participant unavailable for its own reason (its restart budget spent)
// keeps that reason through the verdict and the recovery: its partner's
// message is still refused, and only the user's next message makes one new
// attempt, as for any unavailable participant.
func TestRecoveryRequiredKeepsAnUnavailableParticipantsOwnReason(t *testing.T) {
	h := newHarness(t, "claude", "claude")
	for h.storedParticipant(Peer).StateReason != "restart_budget_exhausted" {
		id := h.executionOf(Peer)
		h.executions.end(id, 1)
		h.eventually("restarted or out of budget", func() bool {
			got := h.storedParticipant(Peer)
			return got.StateReason == "restart_budget_exhausted" || (h.executionOf(Peer) != id && got.State == AgentReady)
		})
	}
	h.waitBehindRefusedStart(Primary)
	h.setRecovery(session.RecoveryRequired)
	h.housekeep(1)
	h.eventually("primary unavailable", func() bool { return h.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	if got := h.storedParticipant(Peer); got.State != AgentUnavailable || got.StateReason != "restart_budget_exhausted" {
		t.Fatalf("peer after the verdict: %+v", got)
	}

	h.setRecovery("")
	first, err := h.send(freshKey(), Primary, "after the sandbox recovered")
	if err != nil || first.State == MessageFailed {
		t.Fatalf("first message: %+v %v", first, err)
	}
	h.eventually("delivered", func() bool { return h.deliveredMessage(first.ID) == 1 })
	if got := h.storedParticipant(Peer); got.State != AgentUnavailable || got.StateReason != "restart_budget_exhausted" {
		t.Fatalf("peer after the recovery: %+v", got)
	}
	h.attached(Primary)
	primary := h.executionOf(Primary)
	before := len(h.executions.process(primary).replies)
	h.executions.sendToPeer(primary, "request-1", "for the peer")
	h.eventually("decided", func() bool { return len(h.executions.process(primary).replies) > before })
	if got := h.executions.process(primary).replies[before]; got.OK || got.Code != "peer_unavailable" {
		t.Fatalf("partner message to a peer out of budget: %+v", got)
	}
	retry, err := h.send(freshKey(), Peer, "try again")
	if err != nil || retry.State == MessageFailed {
		t.Fatalf("user message to the peer: %+v %v", retry, err)
	}
	h.eventually("peer starts again", func() bool { return h.storedParticipant(Peer).State != AgentUnavailable })
}
