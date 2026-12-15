package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// A participant's process has ended only on terminal evidence,
// its terminal frame after V1 read its output, or an accounted loss; never
// on an accepted cancellation or a failure to read. Nothing new of the
// participant starts beside it.

// besideWatch records every execution created while an earlier one of the
// conversation still ran.
type besideWatch struct {
	mu     sync.Mutex
	beside []string
}

func (h *harness) watchBeside() *besideWatch {
	w := &besideWatch{}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.onCreate = func(id string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, earlier := range f.order {
				if earlier != id && !f.processes[earlier].ended {
					w.mu.Lock()
					w.beside = append(w.beside, id+" beside "+earlier)
					w.mu.Unlock()
				}
			}
		}
	})
	return w
}

func (w *besideWatch) check(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.beside) > 0 {
		t.Fatalf("started beside a running process: %v", w.beside)
	}
}

// claudeTurn appends one whole Claude turn to a process's journal.
func (h *harness) claudeTurn(executionID, session, turn string) {
	for _, fields := range []map[string]any{
		{"type": "system", "subtype": "init", "uuid": turn, "user_message_uuids": []string{"message-" + turn}},
		{"type": "assistant", "uuid": "assistant-" + turn, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "words of " + turn}}}},
		{"type": "result", "subtype": "success", "is_error": false, "uuid": "result-" + turn, "duration_ms": 10, "user_message_uuids": []string{"message-" + turn}},
	} {
		fields["session_id"] = session
		encoded, _ := json.Marshal(fields)
		h.executions.push(executionID, "stdout", string(encoded)+"\n")
	}
}

// storedParticipant is a participant as the repository holds it.
func (h *harness) storedParticipant(role Role) Participant {
	stored := h.stored()
	return *stored.Participant(role)
}

// attached waits until the participant's reader follows its process.
func (h *harness) attached(role Role) {
	h.t.Helper()
	h.eventually("attached", func() bool {
		stream := h.snapshot().Snapshot().Participants[role.index()].Stream
		return stream != nil && stream.State == StreamAttached
	})
}

// knownSession makes the fake CLI hold a Claude session, as one that got
// input does, so a resume of it succeeds.
func (h *harness) knownSession(session string) {
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.claudeSessions[session] = true })
}

// eventSeq is the sequence of the first event matching match, 0 if none.
func (h *harness) eventSeq(match func(Event) bool) uint64 {
	for _, event := range h.events() {
		if match(event) {
			return event.Seq
		}
	}
	return 0
}

func turnCompleted(turn string) func(Event) bool {
	return func(e Event) bool {
		return e.Type == EventAgentTurn && e.TurnID == turn && e.Data["phase"] == "completed"
	}
}

// agentStatus matches an agent.status event; an empty field matches any.
func agentStatus(state, reason string) func(Event) bool {
	return func(e Event) bool {
		return e.Type == EventAgentStatus && (state == "" || e.Data["state"] == state) && (reason == "" || e.Data["reason"] == reason)
	}
}

// A stream V1 cannot follow while the process runs: the intent to restart
// is saved before the cancel, and the new generation starts only after the
// old process's terminal frame.
func TestUnreadableOutputOfARunningProcessRestartsItAfterItsEnd(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.attached(Primary)
	beside := h.watchBeside()
	var savedBeforeCancel *Ending
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.fatalStreams = 1
		f.onCancel = func(string) {
			if ending := h.storedParticipant(Primary).Ending; ending != nil {
				copied := *ending
				savedBeforeCancel = &copied
			}
		}
	})
	h.executions.reconnect("runtime-1")
	h.eventually("restarted", func() bool {
		a := h.snapshot().View(Primary)
		return a.Generation == 2 && a.State == AgentReady
	})
	beside.check(t)
	if savedBeforeCancel == nil || savedBeforeCancel.Action != endRestart || savedBeforeCancel.Retry || savedBeforeCancel.ExecutionID != first || savedBeforeCancel.Generation != 1 {
		t.Fatalf("Ending at the cancel = %+v, want restart of generation 1", savedBeforeCancel)
	}
	unreadable := h.eventSeq(func(e Event) bool {
		return agentStatus("", "output_unreadable")(e) && e.Data["code"] == "runtime_identity_changed" && e.Data["execution_id"] == first && fmt.Sprint(e.Data["generation"]) == "1"
	})
	if unreadable == 0 || !h.ended(first) || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("unreadable status %d, first ended %v, Ending %+v:\n%s", unreadable, h.ended(first), h.storedParticipant(Primary).Ending, h.describeEvents())
	}
}

// A lookup the store does not answer says nothing about the process: V1
// keeps it, and the reader attaches again once it can.
func TestUnknownExecutionStateKeepsTheProcess(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.attached(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.fatalStreams, f.lookupFails = 2, 2 })
	h.executions.reconnect("runtime-1")
	h.eventually("attached again", func() bool {
		h.executions.mu.Lock()
		consumed := h.executions.fatalStreams == 0 && h.executions.lookupFails == 0
		h.executions.mu.Unlock()
		stream := h.snapshot().Snapshot().Participants[0].Stream
		return consumed && stream != nil && stream.State == StreamAttached
	})
	var streams []string
	for _, event := range h.eventsOf(EventAgentStream) {
		streams = append(streams, event.Data["state"].(string))
	}
	if !slices.Equal(streams, []string{StreamAttached, StreamReconnecting, StreamAttached}) {
		t.Fatalf("stream states %v: an unreadable stream is not attached", streams)
	}
	a := h.storedParticipant(Primary)
	if a.ExecutionID != first || a.Generation != 1 || a.Ending != nil || len(h.executions.cancels) != 0 || len(h.executions.order) != 1 {
		t.Fatalf("after unanswered lookups: %+v, cancels %v, executions %v", a, h.executions.cancels, h.executions.order)
	}
	if _, err := h.send(freshKey(), Primary, "still here"); err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
}

// A process that finished while no Manager ran: the next Manager reads its
// output to the terminal frame before it ends the generation.
func TestProcessThatEndedDuringAManagerRestartIsDrainedFirst(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.knownSession(session)
	h.attached(Primary)
	h.service.Close()
	h.claudeTurn(first, session, "turn-late")
	h.executions.end(first, 0)
	h.restart()
	h.eventually("restarted", func() bool {
		a := h.snapshot().View(Primary)
		return a.Generation == 2 && a.State == AgentReady
	})
	completed, exited := h.eventSeq(turnCompleted("turn-late")), h.eventSeq(agentStatus("exited", ""))
	if completed == 0 || exited == 0 || completed > exited {
		t.Fatalf("the late turn (%d) must be applied before the process end (%d):\n%s", completed, exited, h.describeEvents())
	}
	if lost := h.eventSeq(func(e Event) bool { return e.Data["reason"] == "lost_during_manager_restart" }); lost != 0 {
		t.Fatalf("a drained process is not lost:\n%s", h.describeEvents())
	}
}

// Stop of a process whose execution has already ended but whose backlog V1
// has not read: the conversation stops only after that output is applied.
func TestStopWaitsForTheBacklogOfAnEndedProcess(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.attached(Primary)
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[0].Stream
		return s != nil && s.State == StreamReconnecting
	})
	h.claudeTurn(first, session, "turn-before-stop")
	h.executions.end(first, 0)
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stop intent saved", func() bool {
		ending := h.storedParticipant(Primary).Ending
		return ending != nil && ending.Action == endStop
	})
	time.Sleep(50 * time.Millisecond)
	if stored := h.stored(); stored.Status == StatusStopped || stored.Participant(Primary).State == AgentStopped {
		t.Fatalf("stopped before the backlog was read: %s / %s", stored.Status, stored.Participant(Primary).State)
	}
	close(detach)
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped && h.runner() == nil })
	completed, stopped := h.eventSeq(turnCompleted("turn-before-stop")), h.eventSeq(agentStatus(string(AgentStopped), ""))
	if completed == 0 || stopped == 0 || completed > stopped || len(h.executions.order) != 1 {
		t.Fatalf("turn %d, stopped %d, executions %v:\n%s", completed, stopped, h.executions.order, h.describeEvents())
	}
	if h.storedParticipant(Primary).Ending != nil {
		t.Fatal("the Ending is cleared with the stopped state")
	}
}

// A failed Codex start shows the participant unavailable at once, but a
// user message sent before its process ended starts the next one only
// after that process's terminal frame.
func TestUnavailableParticipantRestartsForInputOnlyAfterItsProcessEnded(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse, f.slowCancels = refusedThreadStart(), true })
	beside := h.watchBeside()
	request := h.createRequest("codex", "codex")
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	h.startParticipants()
	h.eventually("unavailable, cancel accepted", func() bool {
		h.executions.mu.Lock()
		canceled := len(h.executions.cancels) == 1
		h.executions.mu.Unlock()
		return h.snapshot().View(Primary).State == AgentUnavailable && canceled
	})
	first := h.executions.cancels[0]
	if ending := h.storedParticipant(Primary).Ending; ending == nil || ending.Action != endUnavailable || h.ended(first) {
		t.Fatalf("Ending %+v, first ended %v: want the unavailable intent of a running process", ending, h.ended(first))
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse = nil })
	sent, err := h.send(freshKey(), Primary, "try again")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(h.executions.order) != 1 {
		t.Fatalf("a process started before %s ended: %v", first, h.executions.order)
	}
	h.executions.end(first, 143)
	h.eventually("restarted and delivered", func() bool {
		a := h.snapshot().View(Primary)
		return a.Generation == 2 && a.State == AgentReady && h.eventSeq(func(e Event) bool {
			return e.Type == EventMessageDelivered && e.Data["message_id"] == id
		}) != 0
	})
	beside.check(t)
}

// The Manager ends between saving an idle Ending and its cancel. The next
// Manager keeps the intent: it cancels the process, reads it to its end and
// publishes the idle stop once, starting nothing.
func TestIdleEndingSavedBeforeARestartIsFinishedByTheNextManager(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.attached(Primary) // idle only once its output is read
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failCancels = 1 })
	h.clock.Add(2 * time.Hour)
	h.onRunner(func(r *runner) { r.housekeeping() })
	if ending := h.storedParticipant(Primary).Ending; ending == nil || ending.Action != endIdle || h.ended(first) {
		t.Fatalf("Ending %+v, ended %v: want a saved idle intent and a running process", ending, h.ended(first))
	}
	h.restart()
	h.onRunner(func(r *runner) { r.housekeeping() })
	idleStops := func() (idle int) {
		for _, event := range h.eventsOf(EventConversationStatus) {
			if event.Data["reason"] == "idle_stopped" {
				idle++
			}
		}
		return idle
	}
	// The state is saved with its events, which are published after it.
	h.eventually("idle", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.State == AgentIdle && stored.Ending == nil && idleStops() > 0
	})
	h.onRunner(func(r *runner) { r.housekeeping() })
	idle := idleStops()
	reasons := h.executions.cancelReasons
	if idle != 1 || !h.ended(first) || len(h.executions.order) != 1 || !slices.Equal(reasons, []execution.CancelReason{execution.CancelPairIdle, execution.CancelPairIdle}) {
		t.Fatalf("idle_stopped %d, ended %v, executions %v, cancel causes %v:\n%s", idle, h.ended(first), h.executions.order, reasons, h.describeEvents())
	}
}

// A send_to_peer request in the backlog of a process being stopped is read
// with the rest and refused as the conversation's (pair_stopped); nothing
// reaches the partner.
func TestPeerRequestOfAStoppingProcessIsRefused(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary := h.executionOf(Primary)
	h.attached(Primary)
	h.attached(Peer)
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[0].Stream
		return s != nil && s.State == StreamReconnecting
	})
	h.executions.sendToPeer(primary, "req-late", "too late")
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	close(detach)
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped && h.runner() == nil })
	refused := h.eventSeq(func(e Event) bool { return e.Type == EventMessageRefused && e.Data["code"] == "pair_stopped" })
	replies := h.executions.process(primary).replies
	if refused == 0 || len(replies) != 1 || replies[0].Code != "pair_stopped" || len(h.eventsOf(EventMessage)) != 0 {
		t.Fatalf("refused %d, replies %+v:\n%s", refused, replies, h.describeEvents())
	}
}

// A Codex turn/start or turn/steer answered successfully before a stop, but
// read only while the process ends: the answer still delivers the message,
// before the participant's `stopped`, and nothing more is written.
func TestCodexAnswerReadWhileStoppingDeliversItsMessage(t *testing.T) {
	for _, method := range []string{"start", "steer"} {
		t.Run(method, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.executionOf(Primary)
			h.attached(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.processes[id].hold = true })
			if method == "steer" {
				if _, err := h.send(freshKey(), Primary, "first"); err != nil {
					t.Fatal(err)
				}
				h.eventually("working", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
			}
			detach := make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
			h.executions.reconnect("runtime-1")
			h.eventually("reconnecting", func() bool {
				s := h.snapshot().Snapshot().Participants[0].Stream
				return s != nil && s.State == StreamReconnecting
			})
			written := len(h.executions.process(id).inputs)
			lateMessage, err := h.send(freshKey(), Primary, "answered late")
			late := lateMessage.ID
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("written", func() bool { return len(h.executions.process(id).inputs) == written+1 })
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			close(detach)
			h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped && h.runner() == nil })
			delivered := h.eventSeq(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == late })
			dropped := h.eventSeq(func(e Event) bool { return e.Type == EventMessageDropped && e.Data["message_id"] == late })
			stopped := h.eventSeq(agentStatus(string(AgentStopped), ""))
			if delivered == 0 || dropped != 0 || delivered > stopped || len(h.executions.process(id).inputs) != written+1 {
				t.Fatalf("delivered %d, dropped %d, stopped %d, inputs %d→%d:\n%s", delivered, dropped, stopped, written, len(h.executions.process(id).inputs), h.describeEvents())
			}
		})
	}
}

// Input the process has not confirmed keeps its participant from the idle
// stop; once the confirmation is read, the idle stop proceeds.
func TestUnconfirmedInputIsNotIdle(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.attached(Primary)
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[0].Stream
		return s != nil && s.State == StreamReconnecting
	})
	if _, err := h.send(freshKey(), Primary, "unconfirmed"); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(2 * time.Hour)
	h.onRunner(func(r *runner) { r.housekeeping() })
	if a := h.storedParticipant(Primary); a.Ending != nil || a.State != AgentReady {
		t.Fatalf("idle with unconfirmed input: %s, Ending %+v", a.State, a.Ending)
	}
	close(detach)
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	// Ready right after the delivery is before the turn started: wait for
	// its end.
	h.eventually("turn ended", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentTurn), func(e Event) bool { return e.Data["phase"] == "completed" }) &&
			h.snapshot().View(Primary).State == AgentReady
	})
	h.clock.Add(2 * time.Hour)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
}

// A process that ended but left resources running (resource_state
// retained) stays owned: V1 releases them, and until they drained nothing
// new of the participant starts and a stop does not finish, across a
// Manager restart too.
func TestRetainedResourcesOfAnEndedProcessStayOwned(t *testing.T) {
	for _, then := range []string{"restart", "stop"} {
		for _, managerRestart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/manager restart %v", then, managerRestart), func(t *testing.T) {
				h := newSoloHarness(t, "claude")
				first := h.executionOf(Primary)
				h.attached(Primary)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
				h.executions.end(first, 1) // it crashed, leaving a child running
				h.eventually("retired", func() bool {
					stored := h.storedParticipant(Primary)
					return slices.Contains(stored.Retiring, first) && stored.ProcessEnded
				})
				if managerRestart {
					h.restart()
				}
				if then == "stop" {
					if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
						t.Fatal(err)
					}
				}
				h.onRunner(func(r *runner) { r.housekeeping() })
				time.Sleep(50 * time.Millisecond)
				h.executions.mu.Lock()
				released, executions := slices.Contains(h.executions.releases, first), len(h.executions.order)
				h.executions.mu.Unlock()
				if !released || executions != 1 || h.stored().Status == StatusStopped {
					t.Fatalf("while retained: released %v, executions %d, status %s", released, executions, h.stored().Status)
				}
				h.executions.drain(first)
				h.onRunner(func(r *runner) { r.housekeeping() })
				if then == "stop" {
					h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
					if len(h.executions.order) != 1 {
						t.Fatalf("a stop started %v", h.executions.order)
					}
					return
				}
				h.eventually("restarted once drained", func() bool {
					a := h.snapshot().View(Primary)
					return a.Generation == 2 && a.State == AgentReady
				})
			})
		}
	}
}

// Every end of a process that leaves resources running is saved as the
// end (ProcessEnded): a later Manager neither reads that process again nor
// takes it for a running one, so a stop after the restart finishes once
// the resources drained, starting nothing.
func TestStopAfterAManagerRestartFinishesAnEndedProcessHoldingResources(t *testing.T) {
	for _, end := range []string{"exited", "idle", "unavailable"} {
		t.Run(end, func(t *testing.T) {
			var h *harness
			retain := func() {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
			}
			switch end {
			case "exited", "idle":
				h = newSoloHarness(t, "claude")
				h.attached(Primary)
				retain()
				if end == "exited" {
					h.executions.end(h.executionOf(Primary), 1)
				} else {
					h.clock.Add(2 * time.Hour)
					h.onRunner(func(r *runner) { r.housekeeping() })
				}
			case "unavailable":
				h = newBareHarness(t)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse, f.slowCancels = refusedThreadStart(), true })
				request := h.createRequest("codex", "codex")
				request.Peer = nil
				c, err := h.service.Create(context.Background(), request)
				if err != nil {
					t.Fatal(err)
				}
				h.pair = c
				h.startParticipants()
				h.eventually("unavailable, cancel accepted", func() bool {
					h.executions.mu.Lock()
					defer h.executions.mu.Unlock()
					return len(h.executions.cancels) == 1
				})
				retain()
				h.executions.end(h.executions.cancels[0], 143)
			}
			first := h.executions.order[0]
			h.eventually("end saved", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.ProcessEnded && stored.Ending == nil && slices.Contains(stored.Retiring, first)
			})
			h.executions.mu.Lock()
			reads := h.executions.streamCalls[first]
			h.executions.mu.Unlock()
			h.restart()
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			time.Sleep(50 * time.Millisecond)
			if status := h.stored().Status; status == StatusStopped {
				t.Fatal("stopped while the ended process's resources were held")
			}
			h.executions.drain(first)
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
			h.executions.mu.Lock()
			defer h.executions.mu.Unlock()
			if len(h.executions.order) != 1 || h.executions.streamCalls[first] != reads {
				t.Fatalf("executions %v, reads of the ended %s %d→%d", h.executions.order, first, reads, h.executions.streamCalls[first])
			}
		})
	}
}

// The half-finished start of a crashed Manager: its execution is retired,
// and the restart waits until that execution ended and its resources
// drained, not only until it ended; also when it ended while no Manager
// ran, and when the conversation is stopped meanwhile.
func TestHalfFinishedStartWaitsForItsResources(t *testing.T) {
	for _, c := range []struct {
		name          string
		endedBefore   bool
		stopMeanwhile bool
	}{{"ended after recovery", false, false}, {"ended before recovery", true, false}, {"ended before recovery, then stop", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "codex", "claude")
			accepted := h.crashAfterAcceptedStart()
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
			if c.endedBefore {
				h.executions.end(accepted, 1)
			}
			h.restart()
			h.eventually("retired and ended", func() bool {
				return h.ended(accepted) && slices.Equal(h.stored().View(Primary).Retiring, []string{accepted})
			})
			if c.stopMeanwhile {
				// Only the half-started execution holds resources; the
				// stopped peer leaves none.
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources = false })
				if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			executions := len(h.executions.order)
			time.Sleep(50 * time.Millisecond)
			if len(h.executions.order) != executions || h.stored().Status == StatusStopped || (!c.stopMeanwhile && h.snapshot().View(Primary).State != AgentRestarting) {
				t.Fatalf("not waiting for retained resources: %v, primary %s, status %s", h.executions.order, h.snapshot().View(Primary).State, h.stored().Status)
			}
			h.executions.drain(accepted)
			h.onRunner(func(r *runner) { r.housekeeping() })
			if c.stopMeanwhile {
				h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
				if len(h.executions.order) != executions {
					t.Fatalf("a stop started %v", h.executions.order)
				}
				return
			}
			h.waitAgents(AgentReady, AgentReady)
			if len(h.stored().View(Primary).Retiring) != 0 {
				t.Fatalf("retiring %v", h.stored().View(Primary).Retiring)
			}
		})
	}
}

// A start whose execution ended at once (a terminal Create result) failed,
// but what that execution left running stays owned: the next start, for
// input, waits until it drained.
func TestStartThatEndedAtOnceStaysOwned(t *testing.T) {
	h := newBareHarness(t)
	logs := &lockedBuffer{}
	h.useLogger(logs)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.retainResources, f.holdResources, f.createEnded = true, true, true
		started := h.clock.Now()
		f.startedAt = &started
		f.onCreate = func(id string) { f.push(id, "stderr", "child failed\n") }
	})
	request := h.createRequest("claude", "claude")
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	h.startParticipants()
	h.eventually("start failed, execution owned", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.State == AgentUnavailable && slices.Equal(stored.Retiring, []string{"exec-1"})
	})
	h.onRunner(func(*runner) {}) // wait for event publication and the warning after the save
	const first = "exec-1"
	exits := h.statuses(Primary, "exited")
	if len(exits) != 1 || exits[0].Generation != 1 || exits[0].ExecutionID != first || exits[0].Data["reason"] != "start_failed" ||
		exits[0].Data["exit_code"] != 1 || exits[0].Data["stderr_tail"] != "child failed" {
		t.Fatalf("exits = %v", exits)
	}
	assertExitWarning(t, logs, first, 1, 1, "start_failed")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createEnded = false })
	sent, err := h.send(freshKey(), Primary, "try again")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.onRunner(func(r *runner) { r.housekeeping() })
	time.Sleep(50 * time.Millisecond)
	if len(h.executions.order) != 1 {
		t.Fatalf("a process started beside the resources of exec-1: %v", h.executions.order)
	}
	h.executions.drain("exec-1")
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("started for the input once drained", func() bool {
		return h.eventSeq(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == id }) != 0
	})
}

func TestQueuedInputStartsFreshAfterAnUnconfirmedFirstClaudeWrite(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	if _, err := h.send(freshKey(), Primary, "unconfirmed first write"); err != nil {
		t.Fatal(err)
	}
	h.eventually("first write", func() bool { return h.writesOf(first, "unconfirmed first write") == 1 })
	if h.storedParticipant(Primary).ConversationStarted {
		t.Fatal("the first native conversation was unexpectedly confirmed")
	}
	second, err := h.send(freshKey(), Primary, "queued input")
	if err != nil {
		t.Fatal(err)
	}
	h.tick(time.Second)
	h.tick(inputStallLimit)
	h.eventually("queued input delivered", func() bool { return h.deliveredMessage(second.ID) == 1 })
	starts := h.eventsOf(EventAgentProcess)
	if len(starts) != 2 || starts[1].Data["reason"] != "started_for_input" || starts[1].Data["settings"].(map[string]any)["resume"] != false {
		t.Fatalf("queued fresh start = %v", starts)
	}
}

func assertExitWarning(t *testing.T, logs *lockedBuffer, id string, generation, code int, reason string) {
	t.Helper()
	count := 0
	for _, record := range logs.records(t) {
		if record["msg"] != "conversation participant exited" {
			continue
		}
		count++
		if record["role"] != "primary" || record["state"] != "exited" || record["reason"] != reason || record["generation"] != float64(generation) ||
			record["execution_id"] != id || record["exit_code"] != float64(code) || record["stderr_tail"] != nil {
			t.Fatalf("exit warning = %v", record)
		}
	}
	if count != 1 {
		t.Fatalf("%d exit warnings in %s", count, logs.String())
	}
}

// A Create whose answer was lost may have started a process: the saved
// start intent stays, the participant's messages wait, and the
// replay finds the execution, which the Claude participant continues;
// across a Manager restart too. Nothing starts beside it meanwhile.
func TestStartWhoseAnswerWasLostIsResolvedBeforeTheNext(t *testing.T) {
	for _, managerRestart := range []bool{false, true} {
		t.Run(fmt.Sprintf("manager restart %v", managerRestart), func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			first := h.executionOf(Primary)
			h.attached(Primary)
			beside := h.watchBeside()
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostCreateAcks = 1 })
			h.executions.end(first, 1) // the restart's Create answer is lost
			h.eventually("unresolved start saved", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.State == AgentRestarting && stored.StateReason == "process_exited" && stored.Wait != nil && stored.Wait.Cause == waitUnresolved &&
					stored.Generation == 2 && len(stored.StartArgv) > 0 && stored.ExecutionID == ""
			})
			lost := h.executions.order[1]
			if managerRestart {
				h.restart()
			}
			sent, err := h.send(freshKey(), Primary, "after the lost start")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("delivered by the next generation", func() bool {
				return h.eventSeq(func(e Event) bool { return e.Type == EventMessageDelivered && e.Data["message_id"] == id }) != 0
			})
			if h.ended(lost) || len(h.executions.order) != 2 || h.executionOf(Primary) != lost {
				t.Fatalf("the lost start %s: ended %v; executions %v, primary runs %s", lost, h.ended(lost), h.executions.order, h.executionOf(Primary))
			}
			if stored := h.storedParticipant(Primary); len(stored.StartArgv) != 0 || len(stored.Retiring) != 0 || stored.Wait != nil || len(stored.Restarts) != 1 {
				t.Fatalf("left: start %v, retiring %v, wait %+v, restarts %v", stored.StartArgv, stored.Retiring, stored.Wait, stored.Restarts)
			}
			beside.check(t)
		})
	}
}

// A start of unknown outcome is resolved only by positive evidence. When
// the stored intent no longer matches what V1 sends (the replay is refused
// as a changed request), the key lookup finds the execution, which stays
// owned: a stop finishes only once it ended and drained.
func TestStartOfUnknownOutcomeWhoseReplayConflictsIsFoundByItsKey(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	accepted := h.crashAfterAcceptedStart()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.keyConflicts, f.retainResources, f.holdResources = true, true, true
	})
	executions := len(h.executions.order)
	h.restart()
	h.eventually("found and retired", func() bool {
		return slices.Equal(h.stored().View(Primary).Retiring, []string{accepted}) && h.ended(accepted)
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources = false })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.onRunner(func(r *runner) { r.housekeeping() })
	time.Sleep(50 * time.Millisecond)
	if h.stored().Status == StatusStopped || len(h.executions.order) != executions {
		t.Fatalf("status %s, executions %v: the found execution must hold the stop", h.stored().Status, h.executions.order)
	}
	h.executions.drain(accepted)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
}

// A replay refused before anything was stored (the sandbox is not ready)
// does not prove the earlier attempt stored nothing: the intent stays, the
// participant starts nothing, and a stop waits, until the key names an
// execution or the sandbox is confirmed gone.
func TestRefusedReplayOfAStartOfUnknownOutcomeProvesNothing(t *testing.T) {
	for _, then := range []string{"late execution", "sandbox deleted"} {
		t.Run(then, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			first := h.executionOf(Primary)
			h.attached(Primary)
			// The restart's Create is answered as lost; it stored nothing, but
			// that is unknown, and every replay is refused from then on.
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.lostCreateAcks = 1
				f.onCreate = func(id string) {
					f.mu.Lock()
					delete(f.processes, id)
					f.order = slices.DeleteFunc(f.order, func(o string) bool { return o == id })
					f.createRefusal = execution.ErrCapacity
					f.onCreate = nil
					f.mu.Unlock()
				}
			})
			h.executions.end(first, 1)
			h.eventually("unresolved start saved and replays refused", func() bool {
				stored := h.storedParticipant(Primary)
				h.executions.mu.Lock()
				defer h.executions.mu.Unlock()
				return stored.Generation == 2 && len(stored.StartArgv) > 0 && stored.ExecutionID == "" &&
					h.executions.createRefusal == execution.ErrCapacity && len(h.executions.order) == 1
			})
			stop, err := h.service.Stop(context.Background(), "owner", h.pair.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored := h.storedParticipant(Primary)
			if stop.Status != StatusActive || stop.StopStatus != StatusStopped || len(stored.StartArgv) == 0 || stored.ExecutionID != "" {
				t.Fatalf("stop did not keep the unresolved start: status=%s stop=%s argv=%v execution=%q",
					stop.Status, stop.StopStatus, stored.StartArgv, stored.ExecutionID)
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
			time.Sleep(50 * time.Millisecond)
			if stored := h.storedParticipant(Primary); h.stored().Status == StatusStopped || len(stored.StartArgv) == 0 {
				t.Fatalf("status %s, start intent %v: a refused replay resolved the start", h.stored().Status, stored.StartArgv)
			}
			if then == "late execution" {
				// The earlier attempt's insert commits late, while the replay
				// is still refused: only the key lookup finds it, and it is
				// retired before the stop finishes.
				refusals := 0
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.keyLookups = 0
					f.onRefusal = func() {
						refusals++
						if _, exists := f.processes["exec-late"]; !exists {
							f.processes["exec-late"] = &fakeProcess{record: execution.Record{ID: "exec-late", OwnerID: "owner", SessionID: h.pair.SessionID,
								IdempotencyKey: fmt.Sprintf("pair-%s-primary-2", h.pair.ID), Status: execution.StateRunning}}
							f.order = append(f.order, "exec-late")
						}
					}
				})
				h.onRunner(func(r *runner) { r.housekeeping() })
				h.eventually("stopped after the late execution ended", func() bool { return h.stored().Status == StatusStopped })
				h.executions.mu.Lock()
				lookups := h.executions.keyLookups
				h.executions.mu.Unlock()
				if !h.ended("exec-late") || refusals == 0 || lookups == 0 {
					t.Fatalf("late execution ended %v after %d refused replays and %d key lookups", h.ended("exec-late"), refusals, lookups)
				}
				return
			}
			h.sandboxes.mu.Lock()
			h.sandboxes.status = session.StateDeleted
			h.sandboxes.mu.Unlock()
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("stopped once the sandbox is gone", func() bool { return h.stored().Status == StatusStopped })
		})
	}
}

func TestSandboxDeletionStopsTheConversationWithoutRestarting(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.sandboxes.mu.Lock()
	h.sandboxes.existing = map[string]session.Record{h.pair.SessionID: {
		ID: h.pair.SessionID, OwnerID: "owner", Status: session.StateDeleting,
		Lifecycle: session.Lifecycle{Delete: &session.DeleteLifecycle{OperationID: "delete-sandbox", Step: session.StepDeleteResources}},
	}}
	h.sandboxes.mu.Unlock()
	if err := h.service.PrepareSandboxDeletion(t.Context(), "owner", h.pair.SessionID); err != nil {
		t.Fatal(err)
	}
	if stored := h.stored(); stored.StopReason != ReasonSandboxClosed || stored.Status.Terminal() {
		t.Fatalf("deletion did not save a pending stop: %+v", stored)
	}

	h.executions.end(first, 137)
	h.eventually("agent stopped after runtime exit", func() bool { return h.storedParticipant(Primary).State == AgentStopped })
	if h.stored().Status.Terminal() {
		t.Fatal("conversation ended before sandbox deletion was confirmed")
	}
	if err := h.service.PrepareSandboxDeletion(t.Context(), "owner", h.pair.SessionID); err != nil {
		t.Fatal(err)
	}
	h.sandboxes.mu.Lock()
	h.sandboxes.existing[h.pair.SessionID] = session.Record{ID: h.pair.SessionID, OwnerID: "owner", Status: session.StateDeleted}
	h.sandboxes.mu.Unlock()
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("conversation stop published", func() bool { return len(h.eventsOf(EventConversationStatus)) >= 2 })
	for _, event := range h.eventsOf(EventAgentStatus) {
		if event.Data["state"] == string(AgentRestarting) || event.Data["state"] == string(AgentUnavailable) {
			t.Fatalf("unexpected restart or failure after deletion: %s", h.describeEvents())
		}
	}
	statuses := h.eventsOf(EventConversationStatus)
	h.executions.mu.Lock()
	executionCount := len(h.executions.order)
	h.executions.mu.Unlock()
	if len(statuses) != 2 || statuses[1].Data["reason"] != ReasonSandboxClosed || h.stored().Status != StatusStopped || executionCount != 1 {
		t.Fatalf("deletion did not close the original execution with one terminal event: %s", h.describeEvents())
	}
}

func TestSandboxDeletionPreparationWithoutLiveRunner(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.service.Close()
	service := h.newService()
	t.Cleanup(service.Close)
	service.recovered.Store(true)
	if id, err := service.OpenConversationID(t.Context(), "owner", h.pair.SessionID); err != nil || id != h.pair.ID {
		t.Fatalf("open conversation=%q, error=%v", id, err)
	}
	if err := service.PrepareSandboxDeletion(t.Context(), "owner", h.pair.SessionID); err != nil {
		t.Fatalf("an open conversation without a runner blocked deletion: %v", err)
	}
}

func TestSandboxDeletionStopsAfterPreparationFails(t *testing.T) {
	for _, preparationErr := range []error{ErrRecovering, context.DeadlineExceeded} {
		t.Run(preparationErr.Error(), func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			first := h.executionOf(Primary)
			h.sandboxes.mu.Lock()
			h.sandboxes.existing = map[string]session.Record{h.pair.SessionID: {
				ID: h.pair.SessionID, OwnerID: "owner", Status: session.StateDeleting,
				Lifecycle: session.Lifecycle{Delete: &session.DeleteLifecycle{OperationID: "delete-sandbox", Step: session.StepDeleteResources}},
			}}
			h.sandboxes.mu.Unlock()
			var err error
			if errors.Is(preparationErr, ErrRecovering) {
				h.service.Close()
				h.service = h.newService()
				err = h.service.PrepareSandboxDeletion(t.Context(), "owner", h.pair.SessionID)
				if startErr := h.service.Start(t.Context()); startErr != nil {
					t.Fatal(startErr)
				}
			} else {
				entered, release := make(chan struct{}), make(chan struct{})
				if !h.runner().post(t.Context(), func() { close(entered); <-release }) {
					t.Fatal("could not hold the runner")
				}
				<-entered
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
				err = h.service.PrepareSandboxDeletion(ctx, "owner", h.pair.SessionID)
				cancel()
				close(release)
			}
			if !errors.Is(err, preparationErr) || h.stored().StopStatus != "" {
				t.Fatalf("preparation=%v, stop=%s", err, h.stored().StopStatus)
			}
			h.executions.end(first, 137)
			h.eventually("agent stopped after runtime removal", func() bool { return h.storedParticipant(Primary).State == AgentStopped })
			if h.stored().Status.Terminal() {
				t.Fatal("conversation ended before sandbox deletion was confirmed")
			}
			h.sandboxes.mu.Lock()
			h.sandboxes.existing[h.pair.SessionID] = session.Record{ID: h.pair.SessionID, OwnerID: "owner", Status: session.StateDeleted}
			h.sandboxes.mu.Unlock()
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("conversation stop published", func() bool { return len(h.eventsOf(EventConversationStatus)) >= 2 })
			statuses := h.eventsOf(EventConversationStatus)
			if len(statuses) != 2 || statuses[1].Data["reason"] != ReasonSandboxClosed || statuses[1].Data["status"] != string(StatusStopped) {
				t.Fatalf("expected one terminal close event: %s", h.describeEvents())
			}
			for _, event := range h.eventsOf(EventAgentStatus) {
				if state := event.Data["state"]; state == string(AgentRestarting) || state == string(AgentUnavailable) {
					t.Fatalf("published %s after runtime removal: %s", state, h.describeEvents())
				}
			}
		})
	}
}

type blockedProcessEndSandboxRead struct {
	Sandboxes
	block            atomic.Bool
	started, release chan struct{}
}

func (s *blockedProcessEndSandboxRead) Get(ctx context.Context, ownerID, id string) (session.Record, error) {
	if s.block.CompareAndSwap(true, false) {
		close(s.started)
		<-s.release
		return session.Record{Status: session.StateDeleted}, nil
	}
	return s.Sandboxes.Get(ctx, ownerID, id)
}

func TestProcessEndSandboxLookupTimeoutDoesNotBlockRunnerOrLoseExit(t *testing.T) {
	h := newBareHarness(t)
	read := &blockedProcessEndSandboxRead{Sandboxes: h.sandboxes, started: make(chan struct{}), release: make(chan struct{})}
	defer close(read.release)
	h.service.sandboxes = read
	request := h.createRequest("claude", "claude")
	request.Peer = nil
	pair, err := h.service.Create(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = pair
	h.startParticipants()
	h.attached(Primary)
	first := h.executionOf(Primary)
	read.block.Store(true)
	h.executions.end(first, 1)
	select {
	case <-read.started:
	case <-time.After(processEndSandboxLookupTimeout):
		t.Fatal("the terminal frame did not start a sandbox read")
	}
	ctx, cancel := context.WithTimeout(t.Context(), processEndSandboxLookupTimeout/2)
	defer cancel()
	if err := h.runner().call(ctx, func() error { return nil }); err != nil {
		t.Fatalf("sandbox read stalled the command loop: %v", err)
	}
	h.eventually("ordinary restart after sandbox lookup timed out", func() bool {
		return h.storedParticipant(Primary).Generation == 2
	})
}

func TestIdleProcessEndDoesNotReadSandbox(t *testing.T) {
	h := newSoloHarness(t, "claude")
	reads := h.sandboxReads()
	h.onRunner(func(r *runner) { r.endAgent(Primary, AgentIdle, "inactivity") })
	h.eventually("agent became idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
	if got := h.sandboxReads(); got != reads {
		t.Fatalf("idle end performed %d sandbox reads", got-reads)
	}
}

type deletionPreparationRepository struct {
	*memoryRepository
	lookup func() error
}

func (r deletionPreparationRepository) OpenConversationIDOn(context.Context, string, string) (string, error) {
	return "", r.lookup()
}

func TestSandboxDeletionPreparationRetriesOnlyTransientErrorsOnce(t *testing.T) {
	storeFailure := errors.New("conversation store unavailable")
	for _, test := range []struct {
		name          string
		first, second error
		attempts      int
	}{
		{name: "permanent error", first: storeFailure, attempts: 1},
		{name: "persistent timeout", first: context.DeadlineExceeded, second: context.DeadlineExceeded, attempts: 2},
		{name: "recovers on retry", first: ErrRecovering, attempts: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			repo := deletionPreparationRepository{memoryRepository: newMemoryRepository(), lookup: func() error {
				attempts++
				if attempts == 1 {
					return test.first
				}
				return test.second
			}}
			service := NewService(repo, nil, nil, nil)
			t.Cleanup(service.Close)
			wantErr := test.first
			if test.attempts == 2 {
				wantErr = test.second
			}
			if err := service.PrepareSandboxDeletion(t.Context(), "owner", "sandbox"); !errors.Is(err, wantErr) || attempts != test.attempts {
				t.Fatalf("preparation returned %v after %d calls, want %v after %d calls", err, attempts, wantErr, test.attempts)
			}
		})
	}
}

func TestConversationSettlesWhenSandboxDeletionDoesNotReachDeleted(t *testing.T) {
	for _, test := range []struct {
		name       string
		record     session.Record
		err        error
		wantReason string
	}{
		{name: "missing sandbox", err: session.ErrNotFound, wantReason: ReasonSandboxClosed},
		{name: "abandoned deletion", record: session.Record{Status: session.StateReady}, wantReason: ReasonSandboxDeleteIncomplete},
		{name: "failed deletion retaining its cursor", record: session.Record{Status: session.StateFailed, Lifecycle: session.Lifecycle{
			Delete:           &session.DeleteLifecycle{OperationID: "delete-sandbox", Step: session.StepDeleteResources},
			LastDeleteResult: &session.DeleteResult{OperationID: "delete-sandbox", Outcome: "failed"},
		}}, wantReason: ReasonSandboxDeleteIncomplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			first := h.executionOf(Primary)
			if err := h.service.PrepareSandboxDeletion(t.Context(), "owner", h.pair.SessionID); err != nil {
				t.Fatal(err)
			}
			h.sandboxes.mu.Lock()
			test.record.ID, test.record.OwnerID = h.pair.SessionID, "owner"
			h.sandboxes.existing = map[string]session.Record{h.pair.SessionID: test.record}
			h.sandboxes.getErr = test.err
			h.sandboxes.mu.Unlock()
			h.executions.end(first, 137)
			h.eventually("conversation stop published", func() bool { return len(h.eventsOf(EventConversationStatus)) >= 2 })
			last := h.eventsOf(EventConversationStatus)[1]
			if last.Data["status"] != string(StatusStopped) || last.Data["reason"] != test.wantReason {
				t.Fatalf("terminal event=%+v, want stopped with reason %q", last, test.wantReason)
			}
		})
	}
}

// A restart was owed (a reader V1 could not follow) when a stop came whose
// intent could not be saved. The old process then ends: the conversation
// stops, and no new process starts.
func TestStopWhoseSaveFailedStillWinsOverAnOwedRestart(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.attached(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.fatalStreams, f.slowCancels = 1, true })
	h.executions.reconnect("runtime-1")
	h.eventually("restart intent saved and canceled", func() bool {
		ending := h.storedParticipant(Primary).Ending
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return ending != nil && ending.Action == endRestart && !ending.Retry && slices.Contains(h.executions.cancels, first)
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err == nil {
		t.Fatal("the stop intent could not be saved")
	}
	h.executions.end(first, 143)
	h.eventually("end applied", func() bool {
		ended := false
		h.onRunner(func(r *runner) { ended = r.conv.Participant(Primary).State == AgentStopped })
		return ended
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if len(h.executions.order) != 1 {
		t.Fatalf("a process started after the stop: %v", h.executions.order)
	}
}

// The Manager dies while the idle end of a process is applied (its save
// failed). The next Manager reads the process to its end again and
// publishes the idle stop once, with the state that says it.
func TestIdleEndIsOneTransitionAcrossAFailedSaveAndARestart(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.attached(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
	h.clock.Add(2 * time.Hour)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("idle intent saved", func() bool { return h.storedParticipant(Primary).Ending != nil })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	h.executions.end(first, 143)
	h.eventually("end applied in memory", func() bool {
		idle := false
		h.onRunner(func(r *runner) { idle = r.conv.Participant(Primary).State == AgentIdle })
		return idle
	})
	if stored := h.storedParticipant(Primary); stored.State != AgentReady || stored.Ending == nil {
		t.Fatalf("stored after the failed save: %s, Ending %+v", stored.State, stored.Ending)
	}
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.eventually("idle", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.State == AgentIdle && stored.Ending == nil
	})
	idleStops := func() int {
		idle := 0
		for _, event := range h.eventsOf(EventConversationStatus) {
			if event.Data["reason"] == "idle_stopped" {
				idle++
			}
		}
		return idle
	}
	// A save writes the state before it publishes its events.
	h.eventually("idle end published", func() bool { return idleStops() > 0 })
	if idle := idleStops(); idle != 1 || len(h.executions.order) != 1 {
		t.Fatalf("idle_stopped %d times, executions %v:\n%s", idle, h.executions.order, h.describeEvents())
	}
}

// The Manager dies after the end of a crashed process was stored and
// before its restart was created: the exit is published once, and the next
// Manager resolves the stored start intent.
func TestRestartIntentIsStoredWithTheExit(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.knownSession(h.snapshot().View(Primary).ConversationID)
	h.attached(Primary)
	block := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.blockCreate = block })
	h.executions.end(first, 1)
	h.eventually("exit and intent stored", func() bool {
		stored := h.storedParticipant(Primary)
		return stored.Generation == 2 && stored.State == AgentRestarting && stored.ExecutionID == ""
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	h.service.Close()
	h.fault(func(m *memoryRepository, f *fakeExecutions) { m.failReplace, f.blockCreate = nil, nil })
	close(block)
	h.restart()
	h.eventually("restarted", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	exits := 0
	for _, event := range h.eventsOf(EventAgentStatus) {
		if event.Data["state"] == "exited" {
			exits++
		}
	}
	if exits != 1 {
		t.Fatalf("exited published %d times:\n%s", exits, h.describeEvents())
	}
}

// Process input that a chunk led to waits for that chunk's save. When the
// save failed and the process then began to end (a reader V1 cannot follow)
// or ended, the waiting input is never written to it.
func TestInputWaitingForAFailedSaveIsNotWrittenToAnEndingProcess(t *testing.T) {
	for _, then := range []string{"unreadable", "ended"} {
		t.Run(then, func(t *testing.T) {
			h := newBareHarness(t)
			detach := make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach, f.slowCancels = detach, true })
			request := h.createRequest("codex", "codex")
			request.Peer = nil
			c, err := h.service.Create(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			h.pair = c
			h.startParticipants()
			h.eventually("initialize written", func() bool {
				h.executions.mu.Lock()
				defer h.executions.mu.Unlock()
				return len(h.executions.order) == 1 && len(h.executions.processes["exec-1"].inputs) == 1
			})
			// The chunk with the initialize answer is applied, its save fails:
			// initialized and thread/start wait for a save.
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
			close(detach)
			h.eventually("answer applied", func() bool {
				applied := false
				h.onRunner(func(r *runner) { applied = len(r.saved) > 0 })
				return applied
			})
			if then == "unreadable" {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.fatalStreams = 1 })
				h.executions.reconnect("runtime-1")
				h.eventually("restart intent in memory", func() bool {
					ending := false
					h.onRunner(func(r *runner) { ending = r.conv.Participant(Primary).Ending != nil })
					return ending
				})
			} else {
				// Its restart waits for what it left running, so the
				// generation stays: only the end itself guards the process.
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
				h.executions.end("exec-1", 1)
				h.eventually("end applied in memory", func() bool {
					owed := false
					h.onRunner(func(r *runner) {
						a := r.conv.Participant(Primary)
						owed = a.Generation == 1 && a.State == AgentRestarting && a.ProcessEnded
					})
					return owed
				})
			}
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			h.onRunner(func(r *runner) { r.housekeeping() })
			time.Sleep(50 * time.Millisecond)
			h.executions.mu.Lock()
			calls := h.executions.inputCalls["exec-1"]
			h.executions.mu.Unlock()
			if inputs := h.executions.process("exec-1").inputs; len(inputs) != 1 || calls != 1 {
				t.Fatalf("exec-1 got %d input calls (%d written) after its end began: %q", calls, len(inputs), inputs)
			}
		})
	}
}
