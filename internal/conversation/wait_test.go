package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// waitEvents are role's agent.status events that start (entered) or end
// (left: waiting null) a wait of its start.
func (h *harness) waitEvents(role Role) (entered, left []Event) {
	for _, e := range h.eventsOf(EventAgentStatus) {
		value, ok := e.Data["waiting"]
		switch {
		case e.Role != role || !ok:
		case value == nil:
			left = append(left, e)
		default:
			entered = append(entered, e)
		}
	}
	return entered, left
}

// messageState is the stored inbox state of message id, or its outcome.
func (h *harness) messageState(id string) string {
	h.t.Helper()
	m, err := h.service.Message(context.Background(), "owner", h.pair.ID, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return m.State
}

// deliveredMessage counts the deliveries of message id.
func (h *harness) deliveredMessage(id string) int {
	return h.countEvents(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == id })
}

func (h *harness) countEvents(match func(Event) bool) (n int) {
	for _, e := range h.events() {
		if match(e) {
			n++
		}
	}
	return n
}

// claudeTurnOpens starts a Claude turn that stays open; claudeTurnCloses
// ends it.
func (h *harness) claudeTurnOpens(executionID, session, turn string) {
	encoded, _ := json.Marshal(map[string]any{"type": "system", "subtype": "init", "uuid": turn, "session_id": session, "user_message_uuids": []string{"message-" + turn}})
	h.executions.push(executionID, "stdout", string(encoded)+"\n")
}

func (h *harness) claudeTurnCloses(executionID, session, turn string) {
	encoded, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": "result-" + turn, "duration_ms": 10, "session_id": session, "user_message_uuids": []string{"message-" + turn}})
	h.executions.push(executionID, "stdout", string(encoded)+"\n")
}

func (h *harness) housekeep(times int) {
	for range times {
		h.onRunner(func(r *runner) { r.housekeeping() })
	}
}

func TestRefusedCreateReportsItsCodeWithoutStartingAProcess(t *testing.T) {
	for _, c := range []struct {
		refusal error
		code    string
	}{
		{execution.ErrSandboxDeleting, "sandbox_deleting"},
		{execution.ErrNotFound, "sandbox_not_found"},
		{execution.ErrInvalidInput, "invalid_input"},
		{execution.ErrUnsupportedRuntime, "unsupported_runtime"},
	} {
		t.Run(c.code, func(t *testing.T) {
			h := codexPeerPair(t, func(f *fakeExecutions) { f.createRefusal = c.refusal })
			logs := &lockedBuffer{}
			h.useProductionLogger(logs)
			h.partnerMessage("r1", "first attempt")
			h.eventually("unavailable", func() bool { return len(h.statuses(Peer, "unavailable")) == 1 })
			h.onRunner(func(*runner) {}) // the warning follows event publication in the same save
			failed := h.statuses(Peer, "unavailable")[0]
			if failed.Generation != 1 || failed.ExecutionID != "" || failed.Data["reason"] != "start_failed" || failed.Data["code"] != c.code ||
				failed.Data["execution_id"] != nil || h.exits(Peer) != 0 || len(h.codexExecutions()) != 0 {
				t.Fatalf("refusal event = %+v\n%s", failed, h.describeEvents())
			}
			found := slices.ContainsFunc(logs.records(t), func(record map[string]any) bool {
				return record["msg"] == "conversation participant unavailable" && record["reason"] == "start_failed" &&
					record["role"] == "peer" && record["generation"] == float64(1) && record["code"] == c.code && record["execution_id"] == nil
			})
			if !found {
				t.Fatalf("refusal warning missing: %s", logs.String())
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
			message, err := h.send(freshKey(), Peer, "try again")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("delivered", func() bool { return h.deliveredMessage(message.ID) == 1 })
			var starts []Event
			for _, e := range h.eventsOf(EventAgentProcess) {
				if e.Role == Peer {
					starts = append(starts, e)
				}
			}
			if len(starts) != 1 || starts[0].Generation != 2 || starts[0].ExecutionID != h.executionOf(Peer) || starts[0].Data["reason"] != "started_for_input" {
				t.Fatalf("first process = %+v", starts)
			}
		})
	}
}

// A restart the sandbox cannot take now waits for it instead of
// failing. What the participant is owed stays accepted, the wait is
// published once (agent.status with waiting, the snapshot), the same start
// is repeated with no restart counted and nothing published, and once the
// sandbox takes it the message is delivered once and the wait ends.
func TestRefusedStartWaitsForTheSandbox(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("waiting", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.Wait != nil && stored.Wait.Cause == waitSandbox
			})
			stored := h.storedParticipant(Primary)
			since := stored.Wait.Since
			if stored.State != AgentRestarting || stored.StateReason != "process_exited" || len(stored.StartArgv) == 0 || stored.ExecutionID != "" || len(stored.Restarts) != 1 {
				t.Fatalf("waiting participant = %+v", stored)
			}
			sent, err := h.send(freshKey(), Primary, "while the sandbox is down")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			events := len(h.events())
			h.housekeep(5)
			if stored := h.storedParticipant(Primary); len(h.executions.order) != 1 || len(stored.Restarts) != 1 || !stored.Wait.Since.Equal(since) {
				t.Fatalf("repeats: executions %v, restarts %v, wait %+v", h.executions.order, stored.Restarts, stored.Wait)
			}
			if len(h.events()) != events || h.messageState(id) != MessageAccepted {
				t.Fatalf("repeats published %d events; message %s\n%s", len(h.events())-events, h.messageState(id), h.describeEvents())
			}
			shown := h.snapshot().Snapshot().Participants[Primary.index()]
			if shown.Waiting == nil || shown.Waiting.Cause != waitSandbox || shown.State != AgentRestarting {
				t.Fatalf("snapshot = %+v", shown)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
			h.housekeep(1)
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			entered, left := h.waitEvents(Primary)
			if len(entered) != 1 || len(left) != 1 || entered[0].Data["state"] != "restarting" || left[0].Data["state"] != "restarting" {
				t.Fatalf("wait events: entered %v, left %v", entered, left)
			}
			if waiting := entered[0].Data["waiting"].(map[string]any); waiting["cause"] != waitSandbox || waiting["since"] != since.UTC().Format(time.RFC3339Nano) {
				t.Fatalf("waiting = %v", waiting)
			}
			if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.Restarts) != 1 || len(h.executions.order) != 2 {
				t.Fatalf("after the wait: %+v, executions %v", stored, h.executions.order)
			}
		})
	}
}

// A first start waits like a restart, and a message to a
// waiting participant does not start a second attempt beside it.
func TestFirstStartWaitsAndNewMessagesJoinIt(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.createRefusal = execution.ErrCapacity })
	first := h.partnerMessage("r1", "first")
	h.eventually("waiting", func() bool { w := h.storedParticipant(Peer).Wait; return w != nil && w.Cause == waitCapacity })
	if stored := h.storedParticipant(Peer); stored.State != AgentStarting || stored.StateReason != "started_for_input" {
		t.Fatalf("waiting peer = %s/%s", stored.State, stored.StateReason)
	}
	second := h.partnerMessage("r2", "second")
	directMessage, err := h.send(freshKey(), Peer, "from the owner")
	direct := directMessage.ID
	if err != nil {
		t.Fatal(err)
	}
	h.housekeep(3)
	if processes := h.codexExecutions(); len(processes) != 0 {
		t.Fatalf("started beside the wait: %v", processes)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("all delivered", func() bool {
		return h.deliveredMessage(first) == 1 && h.deliveredMessage(second) == 1 && h.deliveredMessage(direct) == 1
	})
	if processes := h.codexExecutions(); len(processes) != 1 {
		t.Fatalf("processes %v", processes)
	}
	if entered, left := h.waitEvents(Peer); len(entered) != 1 || len(left) != 1 {
		t.Fatalf("wait events: entered %v, left %v", entered, left)
	}
}

// A sandbox being deleted never takes the start: it fails as
// before, and what the participant was owed is dropped with a notice.
func TestStartIntoADeletedSandboxFails(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxDeleting })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unavailable", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.State == AgentUnavailable && stored.StateReason == "start_failed"
	})
	if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.StartArgv) != 0 {
		t.Fatalf("failed start left %+v", stored)
	}
	if entered, _ := h.waitEvents(Primary); len(entered) != 0 {
		t.Fatalf("a deleted sandbox was waited for: %v", entered)
	}
}

// The retry of a failed Codex handshake that then waits
// for the sandbox keeps why it restarts and the handshake step (reason,
// phase); the wait is shown beside them, and the retry counts one restart.
func TestHandshakeRetryThatWaitsKeepsItsReason(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) {
		f.failInitialize = true
		// The failed process is canceled for the retry; the retry's Create
		// is refused.
		f.onCancel = func(string) {
			f.mu.Lock()
			f.failInitialize, f.createRefusal, f.onCancel = false, execution.ErrSandboxNotReady, nil
			f.mu.Unlock()
		}
	})
	id := h.partnerMessage("r1", "for the peer")
	h.eventually("waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	// A save writes the state before it publishes its events.
	h.eventually("wait published", func() bool { entered, _ := h.waitEvents(Peer); return len(entered) > 0 })
	stored := h.storedParticipant(Peer)
	if stored.State != AgentRestarting || stored.StateReason == "" || stored.StateReason == "process_exited" || stored.StatePhase != "initialize" || len(stored.Restarts) != 1 {
		t.Fatalf("waiting retry = %s/%s phase %q restarts %v", stored.State, stored.StateReason, stored.StatePhase, stored.Restarts)
	}
	entered, _ := h.waitEvents(Peer)
	if len(entered) != 1 || entered[0].Data["reason"] != stored.StateReason || entered[0].Data["phase"] != "initialize" {
		t.Fatalf("wait event = %v", entered)
	}
	if shown := h.snapshot().Snapshot().Participants[Peer.index()]; shown.StatePhase != "initialize" || shown.Waiting == nil {
		t.Fatalf("snapshot = %+v", shown)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
	if stored := h.storedParticipant(Peer); len(stored.Restarts) != 1 || stored.Wait != nil || len(h.codexExecutions()) != 2 {
		t.Fatalf("after: restarts %v, wait %+v, processes %v", stored.Restarts, stored.Wait, h.codexExecutions())
	}
}

// A Stop ends a wait the sandbox refused: the start intent is
// dropped with the stop, so no later Manager replays it.
func TestStopEndsARefusedWait(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.StartArgv) != 0 || stored.State != AgentStopped {
		t.Fatalf("stopped participant = %+v", stored)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.restart()
	time.Sleep(50 * time.Millisecond)
	if len(h.executions.order) != 1 {
		t.Fatalf("a stopped wait was replayed: %v", h.executions.order)
	}
}

// A Create that failed without saying whether it stored
// anything (a store error, an output grant) leaves the start of unknown
// outcome: what the participant is owed waits, the replay resolves it, and
// a Stop meanwhile stays stopping until it is resolved.
func TestStartOfUnknownOutcomeWaitsUntilResolved(t *testing.T) {
	for _, c := range []struct {
		kind string
		stop bool
	}{{"claude", false}, {"codex", false}, {"claude", true}} {
		t.Run(c.kind+map[bool]string{true: " stop"}[c.stop], func(t *testing.T) {
			h := newSoloHarness(t, c.kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.createRefusal = errors.New("output budget: lock timeout")
			})
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("unresolved", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitUnresolved })
			sent, err := h.send(freshKey(), Primary, "kept")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			if c.stop {
				if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
			}
			h.housekeep(3)
			if stored := h.stored(); len(h.executions.order) != 1 || len(stored.View(Primary).StartArgv) == 0 || stored.Status == StatusStopped {
				t.Fatalf("unresolved: executions %v, status %s, start %v", h.executions.order, stored.Status, stored.View(Primary).StartArgv)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
			h.housekeep(1)
			if c.stop {
				h.eventually("stopped once resolved", func() bool { return h.stored().Status == StatusStopped })
				if len(h.executions.order) != 2 || !h.ended(h.executions.order[1]) {
					t.Fatalf("the replay's execution %v must be stopped", h.executions.order)
				}
				return
			}
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			// Claude continues what the replay found; Codex retires it and
			// starts the next generation once it is gone.
			want := map[string]int{"claude": 2, "codex": 3}[c.kind]
			if stored := h.storedParticipant(Primary); len(h.executions.order) != want || stored.Wait != nil || len(stored.Restarts) != 1 {
				t.Fatalf("executions %v, participant %+v", h.executions.order, stored)
			}
			// No Manager restarted: the start keeps its own reason.
			if n := h.countEvents(func(e Event) bool { return e.Type == EventAgentStatus && e.Data["reason"] == "manager_restart" }); n != 0 {
				t.Fatalf("published as a Manager restart:\n%s", h.describeEvents())
			}
		})
	}
}

// After a Manager restart a stored wait proves nothing about the
// last Create: the start is resolved by its replay like any start of
// unknown outcome. Its messages stay, the wait keeps its start time, and
// the message is delivered once. A start whose stored wait is gone (an
// older release saved it, or the Manager ended before the wait was saved)
// shows its wait again.
func TestWaitAcrossAManagerRestart(t *testing.T) {
	for _, c := range []struct {
		kind string
		lost bool
	}{{"claude", false}, {"codex", false}, {"codex", true}} {
		t.Run(c.kind+map[bool]string{true: " wait lost"}[c.lost], func(t *testing.T) {
			h := newSoloHarness(t, c.kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
			since := h.storedParticipant(Primary).Wait.Since
			sent, err := h.send(freshKey(), Primary, "across")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			h.service.Close()
			if c.lost {
				h.repo.mu.Lock()
				stored := h.repo.pairs[h.pair.ID]
				stored.Participants[Primary.index()].Wait = nil
				h.repo.pairs[h.pair.ID] = stored
				h.repo.mu.Unlock()
			}
			h.restart()
			h.housekeep(2)
			stored := h.storedParticipant(Primary)
			if stored.Wait == nil || stored.Wait.Cause != waitSandbox || (!c.lost && !stored.Wait.Since.Equal(since)) || len(h.executions.order) != 1 || h.messageState(id) != MessageAccepted {
				t.Fatalf("after the restart: wait %+v (since %s), executions %v, message %s", stored.Wait, since, h.executions.order, h.messageState(id))
			}
			if shown := h.lastWaiting(Primary); shown == nil || shown["cause"] != waitSandbox {
				t.Fatalf("events show %v", shown)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
			h.housekeep(1)
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.Restarts) != 1 {
				t.Fatalf("after: %+v", stored)
			}
		})
	}
}

// A start that waits is no activity of its partner. A quiet
// partner is still stopped for inactivity (it may hold the execution slot
// the start waits for), one at work is not, and the conversation is not
// reported idle while a start waits.
func TestQuietPartnerIdlesWhileTheOtherStartWaits(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrCapacity })
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("peer waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	primary := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.claudeTurnOpens(primary, session, "t1")
	h.eventually("primary working", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
	h.tick(idleTimeout)
	h.housekeep(1)
	if h.idleEnding(Primary) {
		t.Fatal("a working partner was stopped for inactivity")
	}
	h.claudeTurnCloses(primary, session, "t1")
	h.eventually("turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.tick(idleTimeout)
	h.eventually("primary idle", func() bool { return h.idleEnding(Primary) })
	h.eventually("primary ended", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
	for _, e := range h.eventsOf(EventConversationStatus) {
		if e.Data["reason"] == "idle_stopped" {
			t.Fatalf("reported idle while a start waits: %v", e)
		}
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("peer started", func() bool {
		return h.storedParticipant(Peer).Wait == nil && h.storedParticipant(Peer).ExecutionID != ""
	})
}

// lastWaiting is the wait the events published for role, as a client that
// applies every agent.status sees it: nil when none goes on.
func (h *harness) lastWaiting(role Role) map[string]any {
	var shown map[string]any
	for _, e := range h.eventsOf(EventAgentStatus) {
		if e.Role == role {
			shown, _ = e.Data["waiting"].(map[string]any)
		}
	}
	return shown
}

// Every agent.status of a participant whose
// start still waits carries that wait. A first start waits, the Manager
// restarts and finds the sandbox's processes stopped, the next generation
// starts and is refused the same way: the events and the snapshot show
// the same wait, from its first start.
func TestWaitIsShownTheSameByEventsAndSnapshot(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
	id := h.partnerMessage("r1", "for the peer")
	h.eventually("waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	since := h.storedParticipant(Peer).Wait.Since
	h.sandboxes.mu.Lock()
	h.sandboxes.status = session.StateDeleted // processes stopped: the start is resolved
	h.sandboxes.mu.Unlock()
	h.restart()
	h.eventually("next generation", func() bool { return h.storedParticipant(Peer).StateReason == "manager_restart" })
	h.sandboxes.mu.Lock()
	h.sandboxes.status = ""
	h.sandboxes.mu.Unlock()
	h.housekeep(2)
	shown, stored := h.lastWaiting(Peer), h.snapshot().Snapshot().Participants[Peer.index()].Waiting
	if stored == nil || shown == nil || shown["cause"] != stored.Cause || shown["since"] != since.UTC().Format(time.RFC3339Nano) || !stored.Since.Equal(since) {
		t.Fatalf("events show %v, snapshot %+v (since %s)\n%s", shown, stored, since, h.describeEvents())
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
	if h.lastWaiting(Peer) != nil || h.snapshot().Snapshot().Participants[Peer.index()].Waiting != nil {
		t.Fatalf("the wait did not end: %v\n%s", h.lastWaiting(Peer), h.describeEvents())
	}
}

// The idle stop of a quiet partner that ends
// only after the waiting start went on (and its turn runs) does not report
// the conversation idle.
func TestLateIdleStopBesideAStartedPartnerIsNoIdleConversation(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrCapacity })
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("peer waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
	primary := h.executionOf(Primary)
	h.tick(idleTimeout)
	h.eventually("primary ending", func() bool { return h.idleEnding(Primary) })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal, f.slowCancels = nil, false })
	h.housekeep(1)
	h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
	h.holdTurns(Peer)
	sent, err := h.send(freshKey(), Peer, "work")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("peer working", func() bool { return h.deliveredMessage(id) == 1 && h.snapshot().View(Peer).State == AgentWorking })
	h.executions.end(primary, 0) // the idle stop's late terminal
	h.eventually("primary idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
	for _, e := range h.eventsOf(EventConversationStatus) {
		if e.Data["reason"] == "idle_stopped" {
			t.Fatalf("idle while the peer works: %v", e)
		}
	}
}

// What proves that a start stored nothing is only
// the answer to its last Create. A wait the sandbox refused whose next
// Create's outcome is unknown is a start of unknown outcome: a Stop then
// stays stopping until it is resolved, and keeps its start intent.
func TestStopAfterARefusedWaitTurnedUnknown(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrSandboxNotReady })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitSandbox })
	start := h.storedParticipant(Primary)
	h.clock.Add(time.Minute) // a later cause keeps when the wait began
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.createRefusal = errors.New("output budget: lock timeout")
	})
	h.housekeep(1)
	h.eventually("unknown", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitUnresolved })
	if stored := h.storedParticipant(Primary); stored.Generation != start.Generation || stored.ProcessKey != start.ProcessKey || !slices.Equal(stored.StartArgv, start.StartArgv) ||
		!stored.Wait.Since.Equal(start.Wait.Since) {
		t.Fatalf("the repeats changed the start: %+v, was %+v", stored, start)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.housekeep(2)
	if stored := h.stored(); stored.Status == StatusStopped || len(stored.View(Primary).StartArgv) == 0 {
		t.Fatalf("stopped before the unknown start was resolved: %s, start %v", stored.Status, stored.View(Primary).StartArgv)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if len(h.executions.order) != 2 || !h.ended(h.executions.order[1]) {
		t.Fatalf("the replay's execution %v must be stopped", h.executions.order)
	}
}

// A start of unknown outcome whose execution is
// found is no longer a wait for its Create: while the found Codex process
// is stopped and what it left drains, no wait is shown.
func TestFoundStartIsNoLongerAWait(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.createRefusal = errors.New("output budget: lock timeout")
	})
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unresolved", func() bool { return h.storedParticipant(Primary).Wait != nil })
	sent, err := h.send(freshKey(), Primary, "after the drain")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.createRefusal, f.retainResources, f.holdResources = nil, true, true
	})
	h.housekeep(1)
	h.eventually("found and retired", func() bool { return len(h.storedParticipant(Primary).Retiring) == 1 })
	h.housekeep(1)
	if stored := h.storedParticipant(Primary); stored.Wait != nil || h.lastWaiting(Primary) != nil || h.deliveredMessage(id) != 0 {
		t.Fatalf("while the found process drains: wait %+v, shown %v", stored.Wait, h.lastWaiting(Primary))
	}
	found := h.storedParticipant(Primary).Retiring[0]
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = false, false })
	h.executions.drain(found)
	h.housekeep(1)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
}

// A first start of unknown outcome stays a first start once
// resolved: starting with its own reason, never a restart.
func TestFirstStartOfUnknownOutcomeStaysAFirstStart(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.createRefusal = errors.New("output budget: lock timeout") })
	id := h.partnerMessage("r1", "first")
	h.eventually("unresolved", func() bool { w := h.storedParticipant(Peer).Wait; return w != nil && w.Cause == waitUnresolved })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
	if restarting := h.statuses(Peer, "restarting"); len(restarting) != 0 {
		t.Fatalf("a first start shown as a restart: %v", restarting)
	}
	ready := h.statuses(Peer, "ready")
	if len(ready) == 0 || ready[0].Data["reason"] != "started_for_input" || len(h.storedParticipant(Peer).Restarts) != 0 {
		t.Fatalf("ready %v, restarts %v", ready, h.storedParticipant(Peer).Restarts)
	}
}

// The late idle stop of a quiet participant does
// not report the conversation idle while its partner, whose start waited
// meanwhile, runs background work after its turn (a Claude task), which
// Legacy shows as work.
func TestLateIdleStopBesideBackgroundWorkIsNoIdleConversation(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = execution.ErrCapacity })
	h.executions.end(h.executionOf(Peer), 1)
	h.eventually("peer waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
	primary := h.executionOf(Primary)
	h.tick(idleTimeout)
	h.eventually("primary ending", func() bool { return h.idleEnding(Primary) })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal, f.slowCancels = nil, false })
	h.housekeep(1)
	h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
	running, _, _ := claudeBackgroundRows(t)
	for _, row := range running {
		h.executions.push(h.executionOf(Peer), "stdout", string(row.raw)+"\n")
	}
	h.eventually("peer ready with its task", func() bool {
		v := h.snapshot().View(Peer)
		return v.State == AgentReady && len(v.Background) == 1
	})
	h.executions.end(primary, 0) // the idle stop's late terminal
	h.eventually("primary idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
	for _, e := range h.eventsOf(EventConversationStatus) {
		if e.Data["reason"] == "idle_stopped" {
			t.Fatalf("idle while the peer's background task runs: %v", e)
		}
	}
}

// A Create answered after this Manager began to shut down may
// have been accepted. A Stop the runner still runs then keeps owning that
// start: the conversation is not stopped until it is resolved.
func TestStopDuringShutdownKeepsAStartThatMayExist(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		h.tick(idleTimeout)
		h.eventually("idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostCreateAcks = 1 })
		h.onRunner(func(r *runner) {
			running := r.ctx
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			r.ctx = ctx // the Manager shuts down while the Create runs
			r.startAgent(Primary, true, AgentStarting, "resumed_for_input")
			if err := r.requestStop(StatusStopped, "user"); err != nil {
				t.Error(err)
			}
			r.ctx = running
			if r.conv.Status == StatusStopped {
				t.Error("stopped beside a start that may exist")
			}
		})
		// The next commands resolve it (the replay finds the execution), stop
		// it, and only then the conversation. The housekeeping timer does it
		// (the runner ends with the stop, so the test cannot drive it).
		h.within(3*housekeepingPeriod, "stopped once resolved", func() bool { return h.stored().Status == StatusStopped })
		if accepted := h.executions.order[len(h.executions.order)-1]; !h.ended(accepted) {
			t.Fatalf("the accepted execution %s was left running", accepted)
		}
	})
}
