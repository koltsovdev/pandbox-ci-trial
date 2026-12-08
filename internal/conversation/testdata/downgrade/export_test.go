package conversation

// The newer release's side of the downgrade check: each scenario leaves a
// Codex peer at one point of a failed start's retry, of a
// start that waits or of one the runtime refused for room
// (boundary 8) and saves what a Manager would find there. Turn usage adds a
// participant that carries turn data: totals, last turn, Codex running sum.
// The rollback cases include an accepted message with attachments, a
// canceled Claude turn, and an accepted message from another sandbox.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// waitingPeer: the peer opened thread-1 and runs; then its
// process exits and the restart's Create is refused by refusal, or (first)
// its first start is. A partner message waits for it. It returns that
// message's ID.
func waitingPeer(t *testing.T, refusal error, first bool) (*harness, string) {
	if refusal == nil {
		// After a failed handshake: its retry's Create is refused
		// once the failed process is canceled; reason and phase stay.
		h := codexPeerPair(t, func(f *fakeExecutions) {
			f.failInitialize = true
			f.onCancel = func(string) {
				f.mu.Lock()
				f.failInitialize, f.createRefusal, f.onCancel = false, execution.ErrSandboxNotReady, nil
				f.mu.Unlock()
			}
		})
		return h, h.partnerMessage("r1", "for the peer")
	}
	h := codexPeerPair(t, func(*fakeExecutions) {})
	if first {
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = refusal })
		return h, h.partnerMessage("r1", "for the peer")
	}
	h.partnerMessage("r0", "first")
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = refusal })
	all, _ := h.peerProcesses()
	h.executions.end(all[len(all)-1], 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	return h, h.partnerMessage("r1", "for the peer")
}

// For roomPeer, the peer opened
// thread-1 and runs; its process exits and the restart's execution is
// rejected by the runtime because it is full (capacity_exhausted), and a
// partner message waits for it. stage then moves the start on:
//   - retiring: as the refusal saved it, the rejected execution still owned;
//   - reaped: that execution confirmed gone, the next attempt not begun;
//   - next-unsent: the next generation's start saved, its Create unanswered;
//   - next-accepted: that Create accepted, its answer lost;
//   - next-rejected-unknown: that Create rejected for capacity, its answer lost;
//   - dispatch: (no refusal) the restart's Create stored the execution and
//     lost its dispatch answer; the start waits for the runtime.
//
// It returns the waiting message's ID.
func roomPeer(t *testing.T, stage string) (*harness, string) {
	h := codexPeerPair(t, func(*fakeExecutions) {})
	h.partnerMessage("r0", "first")
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if stage == "dispatch" {
			f.dispatchLost = true
		} else {
			f.runtimeFull = "capacity_exhausted"
		}
	})
	all, _ := h.peerProcesses()
	h.executions.end(all[len(all)-1], 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	id := h.partnerMessage("r1", "for the peer")
	next := func(fault func(f *fakeExecutions)) {
		// The runner's own housekeeping runs the attempt once its delay
		// passed: a Create that blocks holds the runner, not the test.
		h.housekeep(1) // the rejected execution is confirmed gone
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { fault(f) })
		h.clock.Add(housekeepingPeriod)
		time.Sleep(housekeepingPeriod)
		synctest.Wait()
	}
	switch stage {
	case "reaped":
		h.housekeep(1)
	case "next-unsent":
		next(func(f *fakeExecutions) { f.runtimeFull, f.blockCreate = "", make(chan struct{}) })
	case "next-accepted":
		next(func(f *fakeExecutions) { f.runtimeFull, f.lostCreateAcks = "", 1 })
	case "next-rejected-unknown":
		next(func(f *fakeExecutions) { f.lostCreateAcks = 1 })
	}
	return h, id
}

// retryingPeer: the peer opened thread-1 and stopped as idle; a partner
// message resumes it and every thread/resume stays unanswered. The first
// failures-1 retries end and restart; the last is saved and its process
// left as fault says. It returns the waiting message's ID.
func retryingPeer(t *testing.T, failures int, last func(f *fakeExecutions)) (*harness, string) {
	h := codexPeerPair(t, func(*fakeExecutions) {})
	h.partnerMessage("r0", "first")
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	h.idleBoth(61 * time.Minute)
	h.onRunner(func(r *runner) { r.startAgent(Primary, true, AgentStarting, "resumed_for_input") })
	h.eventually("primary ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"thread/resume": true} })
	id := h.partnerMessage("r1", "for the peer")
	for failure := 1; failure <= failures; failure++ {
		synctest.Wait()
		if failure == failures {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { last(f) })
		}
		time.Sleep(codexHandshakeTimeout)
		synctest.Wait()
	}
	return h, id
}

func (h *harness) requirePeer(what string, ok func(a Participant) bool) {
	h.t.Helper()
	if a := h.storedParticipant(Peer); !ok(a) {
		h.t.Fatalf("%s: stored peer %+v", what, a)
	}
}

func TestExportDowngradeStates(t *testing.T) {
	dir := handoffDir(t)
	retrySaved := func(restarts int) func(a Participant) bool {
		return func(a Participant) bool {
			return a.Ending != nil && a.Ending.retry() && a.Ending.Phase == "thread_resume" && a.State == AgentRestarting &&
				len(a.Restarts) == restarts && a.ConversationID == "thread-1"
		}
	}
	for _, c := range []struct {
		name     string
		failures int
		last     func(f *fakeExecutions)
		ready    func(a Participant) bool
		before   func(h *harness)
	}{
		// A retry whose process still runs: its cancellation accepted, not done.
		{"retry-running", 1, func(f *fakeExecutions) { f.slowCancels = true }, retrySaved(1), nil},
		// The same with the restart budget spent by it.
		{"retry-running-budget", restartBudget, func(f *fakeExecutions) { f.slowCancels = true }, retrySaved(restartBudget), nil},
		// The process ended after this Manager stopped: its end not read yet.
		{"retry-ended-unread", 1, func(f *fakeExecutions) { f.slowCancels = true }, retrySaved(1), func(h *harness) {
			all, _ := h.peerProcesses()
			h.executions.end(all[len(all)-1], 143)
		}},
		// The retry's end applied; the restart waits for what the process left.
		{"resources-held", 1, func(f *fakeExecutions) { f.retainResources, f.holdResources = true, true }, func(a Participant) bool {
			return a.Ending == nil && a.State == AgentRestarting && a.ProcessEnded && slices.Equal(a.Retiring, []string{a.ExecutionID}) && a.StartArgv == nil &&
				len(a.Restarts) == 1 && a.StateReason == "handshake_timeout" && a.StatePhase == "thread_resume"
		}, nil},
		// The next process's start is saved; its Create has not answered.
		{"half-start-unsent", 1, func(f *fakeExecutions) { f.blockCreate = make(chan struct{}) }, func(a Participant) bool {
			return a.Ending == nil && a.State == AgentRestarting && len(a.StartArgv) > 0 && a.ExecutionID == "" && len(a.Restarts) == 1
		}, nil},
		// The next process runs; its handshake is unanswered.
		{"half-start-handshake", 1, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} }, func(a Participant) bool {
			return a.Ending == nil && a.State == AgentRestarting && a.StartArgv == nil && a.ExecutionID != "" && len(a.Restarts) == 1
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, id := retryingPeer(t, c.failures, c.last)
				synctest.Wait()
				h.requirePeer("before the handoff", c.ready)
				if states := h.peerMessageStates(); !slices.Equal(states, []string{MessageAccepted}) {
					t.Fatalf("message %s to the peer: %v", id, states)
				}
				h.service.Close()
				if c.before != nil {
					c.before(h)
				}
				h.saveHandoff(dir, c.name)
			})
		})
	}
	waitSaved := func(cause string, state AgentState, restarts int) func(a Participant) bool {
		return func(a Participant) bool {
			return a.Wait != nil && a.Wait.Cause == cause && a.State == state && len(a.StartArgv) > 0 && a.ExecutionID == "" && a.Ending == nil &&
				len(a.Restarts) == restarts
		}
	}
	for _, c := range []struct {
		name    string
		refusal error
		first   bool
		ready   func(a Participant) bool
	}{
		// A restart the sandbox cannot take now.
		{"wait-sandbox", execution.ErrSandboxNotReady, false, waitSaved(waitSandbox, AgentRestarting, 1)},
		// A restart whose Create did not say whether it was stored.
		{"wait-unresolved", errors.New("output budget: lock timeout"), false, waitSaved(waitUnresolved, AgentRestarting, 1)},
		// A first start no execution slot can take now.
		{"wait-first", execution.ErrCapacity, true, waitSaved(waitCapacity, AgentStarting, 0)},
		// The retry of a failed handshake whose Create the sandbox refuses.
		{"wait-after-retry", nil, false, func(a Participant) bool {
			return waitSaved(waitSandbox, AgentRestarting, 1)(a) && a.StatePhase == "initialize" && a.StateReason != "process_exited"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, id := waitingPeer(t, c.refusal, c.first)
				synctest.Wait()
				h.eventually("waiting saved", func() bool { return c.ready(h.storedParticipant(Peer)) })
				h.requirePeer("before the handoff", c.ready)
				if states := h.peerMessageStates(); !slices.Equal(states, []string{MessageAccepted}) {
					t.Fatalf("message %s to the peer: %v", id, states)
				}
				h.saveHandoff(dir, c.name)
			})
		})
	}
	roomSaved := func(cause string, intent bool, retiring int) func(a Participant) bool {
		return func(a Participant) bool {
			return a.Wait != nil && a.Wait.Cause == cause && a.State == AgentRestarting && a.StateReason == "process_exited" && (len(a.StartArgv) > 0) == intent &&
				a.ExecutionID == "" && a.Ending == nil && len(a.Retiring) == retiring && len(a.Restarts) == 1 && a.ConversationID == "thread-1"
		}
	}
	// A stop saved without its Ending (that save failed) while the peer's
	// start waits for the runtime to confirm its execution.
	t.Run("room-dispatch-stopping", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := roomPeer(t, "dispatch")
			synctest.Wait()
			h.fault(func(m *memoryRepository, f *fakeExecutions) {
				f.dispatchLost = false
				m.failReplace = func(c Conversation) bool { e := c.Participant(Peer).Ending; return e != nil && e.Action == endStop }
			})
			_, _ = h.service.Stop(context.Background(), h.pair.OwnerID, h.pair.ID)
			synctest.Wait()
			h.service.Close()
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			stored := h.stored()
			if peer := stored.View(Peer); stored.StopStatus == "" || peer.Ending != nil || peer.ExecutionID == "" || peer.Wait == nil || peer.ProcessEnded {
				t.Fatalf("stop %q, peer %+v", stored.StopStatus, peer)
			}
			h.saveHandoff(dir, "room-dispatch-stopping")
		})
	})
	// A success whose recent-configuration write is owed (every
	// write fails), and a create still provisioning: its configuration
	// saved, no success yet.
	for _, c := range []struct {
		name  string
		ready bool
	}{{"recent-owed", true}, {"recent-provisioning", false}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBareHarness(t)
				h.sandboxes.ready = c.ready
				h.repo.failConfigurations = 1 << 30
				p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
				if err != nil {
					t.Fatal(err)
				}
				h.pair = p
				synctest.Wait()
				h.eventually("saved", func() bool { return (h.stored().Status == StatusActive) == c.ready })
				if s := h.stored(); s.Configuration == nil || (s.SucceededAt != nil) != c.ready || s.ConfigurationRecorded {
					t.Fatalf("before the handoff: %+v", s)
				}
				h.saveHandoff(dir, c.name)
			})
		})
	}
	for _, c := range []struct {
		stage string
		ready func(a Participant) bool
	}{
		{"retiring", roomSaved(waitCapacity, false, 1)},
		{"reaped", roomSaved(waitCapacity, false, 0)},
		{"next-unsent", roomSaved(waitCapacity, true, 0)},
		{"next-accepted", roomSaved(waitUnresolved, true, 0)},
		{"next-rejected-unknown", roomSaved(waitUnresolved, true, 0)},
		{"dispatch", func(a Participant) bool {
			return a.Wait != nil && a.Wait.Cause == waitUnresolved && a.State == AgentRestarting && len(a.StartArgv) == 0 && a.ExecutionID != "" && len(a.Restarts) == 1
		}},
	} {
		t.Run("room-"+c.stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, id := roomPeer(t, c.stage)
				synctest.Wait()
				h.eventually("saved", func() bool { return c.ready(h.storedParticipant(Peer)) })
				h.requirePeer("before the handoff", c.ready)
				if states := h.peerMessageStates(); !slices.Equal(states, []string{MessageAccepted}) {
					t.Fatalf("message %s to the peer: %v", id, states)
				}
				h.saveHandoff(dir, "room-"+c.stage)
			})
		})
	}
	// A one-participant conversation after two turns, its
	// process running: the stored participant carries its exact totals, its
	// last turn and its mark: the thread's running sum (Codex), the running
	// cost of the last result (Claude).
	for _, kind := range []string{agents.Claude, agents.Codex} {
		t.Run("turn-data-"+kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := usageHarness(t, kind, nil)
				h.startPrimary()
				h.userTurn("one")
				h.userTurn("two")
				synctest.Wait()
				a := h.storedParticipant(Primary)
				if a.Totals == nil || len(a.Totals.Incomplete) != 0 || a.Totals.Usage.InputTokens == nil || a.LastTurn == nil || a.UsageMark == nil {
					t.Fatalf("turn data before the handoff: %+v %+v %+v", a.Totals, a.LastTurn, a.UsageMark)
				}
				h.saveHandoff(dir, "turn-data-"+kind)
			})
		})
	}
	// A Codex turn open, its figure read: the stored participant
	// carries what the open turn advanced so far (turn_usage).
	t.Run("turn-data-codex-open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := usageHarness(t, agents.Codex, nil)
			h.startPrimary()
			h.userTurn("one")
			id := h.holdTurns(Primary)
			if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: "turn-data-codex-open-two", To: Primary, Text: "two"}); err != nil {
				t.Fatal(err)
			}
			h.eventually("figure of the open turn", func() bool {
				a := h.storedParticipant(Primary)
				return a.TurnUsage != nil && a.TurnUsage.Usage.InputTokens != nil
			})
			synctest.Wait()
			h.holdOff(id) // the turn stays open; a handoff carries no hold
			a := h.storedParticipant(Primary)
			if a.State != AgentWorking || a.Totals == nil || len(a.Totals.Incomplete) != 0 || !reflect.DeepEqual(a.Totals.Usage, usageOf(2)) ||
				!reflect.DeepEqual(a.TurnUsage.Usage, usageOf(1)) || len(a.TurnUsage.Incomplete) != 0 {
				t.Fatalf("open turn before the handoff: %s %+v %+v", a.State, a.Totals, a.TurnUsage)
			}
			h.saveHandoff(dir, "turn-data-codex-open")
		})
	})
	// The message "look" with a.txt and "b b.png", refused once
	// by the runtime before stdin and accepted again: its payload holds the
	// composed text (the block of paths) and the files.
	t.Run("attachments-accepted", func(t *testing.T) {
		h := newSoloHarness(t, agents.Codex)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
		m, err := h.sendFiles("k1", Primary, "look", "a.txt", "b b.png")
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("refused", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 1 })
		payload := h.payloadOf(m.ID)
		want := []FileAttachment{{"a.txt", "/workspace/attachments/a.txt"}, {"b b.png", "/workspace/attachments/b b.png"}}
		if h.message(m.ID).State != MessageAccepted || len(h.writtenInputs(m.ID)) != 0 ||
			payload.Text != "look"+newBlock(want[0].Path, want[1].Path) || !slices.Equal(payload.Files, want) {
			t.Fatalf("before the handoff: %+v, %d writes, %+v", h.message(m.ID), len(h.writtenInputs(m.ID)), payload)
		}
		h.saveHandoff(dir, "attachments-accepted")
	})
	// A running Claude turn was canceled and is over, its process
	// running. The stored participant names the messages its next interrupt
	// would (interrupt_names); the finished operation holds the request ID
	// of its interrupt and the CLI's answer (stopped), an outcome the
	// release before does not know.
	t.Run("claude-cancel-completed", func(t *testing.T) {
		h := newSoloHarness(t, agents.Claude)
		id := h.holdTurns(Primary)
		target := h.runningTurn("k0", "first")
		o, err := h.cancel("c1", Primary, target)
		if err != nil {
			t.Fatal(err)
		}
		// Finished and archived: the operation's own document holds it.
		h.eventually("archived", func() bool {
			stored := h.stored()
			_, err := h.repo.OperationOutcome(context.Background(), h.pair.ID, o.ID)
			return err == nil && len(stored.Operations) == 0 && len(stored.FinishedOperations) == 0 && stored.View(Primary).State == AgentReady
		})
		done, _ := h.repo.OperationOutcome(context.Background(), h.pair.ID, o.ID)
		a := h.storedParticipant(Primary)
		if done.State != OperationCompleted || done.Request == nil || done.Request.RequestID == "" || done.Answer == nil || done.Answer.Outcome != answerStopped ||
			done.TargetEnd == nil || done.TargetEnd.Status != "interrupted" || len(a.InterruptNames) != 1 || h.ended(id) {
			t.Fatalf("before the handoff: operation %+v request %+v answer %+v, names %v", done, done.Request, done.Answer, a.InterruptNames)
		}
		// The canceled turn is over: nothing is held any more.
		h.executions.mu.Lock()
		h.executions.processes[id].hold = false
		h.executions.mu.Unlock()
		h.saveHandoff(dir, "claude-cancel-completed")
	})
	// The room europa (a pair, its sandbox with the messenger)
	// holds the message "ping" of the room io for its primary: admitted,
	// refused once by the runtime before stdin and accepted again. The
	// conversation stores the option's result, the source's rate stamp and
	// the inbox entry's origin; the payload holds the text with V1's label
	// as its first line.
	t.Run("sandbox-message-accepted", func(t *testing.T) {
		rs := newRooms(t)
		io := rs.running("a", true)
		pair := roomRequest("owner", "b", true)
		pair.Peer = &AgentSpec{Kind: "claude", Model: catalogModel("claude"), Effort: "medium"}
		europa := rs.open(pair)
		europa.start()
		rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
		decision := io.sendTo("r1", "europa", "ping")
		if !decision.OK || decision.MessageID == "" {
			t.Fatalf("send = %+v", decision)
		}
		europa.eventually("refused", func() bool { return len(europa.eventsOf(EventMessageRequeued)) == 1 })
		stored, entries := europa.stored(), europa.outsideEntries()
		if stored.Messenger != MessengerOn || len(stored.OutsideRate[io.pair.SessionID]) != 1 || len(entries) != 1 || entries[0].ID != decision.MessageID ||
			entries[0].State != MessageAccepted || entries[0].Outside.Sandbox != "io" {
			t.Fatalf("before the handoff: messenger %q, rate %v, entries %+v", stored.Messenger, stored.OutsideRate, entries)
		}
		if payload := europa.payloadOf(decision.MessageID); payload.Text != "Сообщение от Claude из песочницы io:\nping" || payload.Outside == nil {
			t.Fatalf("payload before the handoff: %+v", payload)
		}
		europa.saveHandoff(dir, "sandbox-message-accepted")
	})
}
