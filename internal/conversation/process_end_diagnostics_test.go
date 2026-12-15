package conversation

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/execution"
)

func pendingPeerReader(h *harness) Participant {
	t := h.t
	t.Helper()
	startCodexPeerPair(h, func(f *fakeExecutions) {
		f.dispatchLost = true
		f.detach = make(chan struct{}) // apply the reader's lookup before any terminal frame
	})
	h.partnerMessage("pending-peer", "start the peer")
	h.eventually("a pending peer start with a reader", func() bool {
		a := h.storedParticipant(Peer)
		return a.ExecutionID != "" && a.PendingStart != nil && a.Wait != nil && a.Wait.Cause == waitUnresolved
	})
	return h.storedParticipant(Peer)
}

type unreadablePeerJournal struct {
	*fakeExecutions
	unreadable chan struct{}
	firstPeer  sync.Once
	peerID     string
	reads      atomic.Int32
}

func (e *unreadablePeerJournal) Stream(ctx context.Context, owner, id string, after uint64, emit func(execution.StreamFrame) error) error {
	if e.process(id).record.Agent.Kind == "codex" {
		e.firstPeer.Do(func() { e.peerID = id })
		if e.peerID == id {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-e.unreadable:
				e.reads.Add(1)
				return &execution.StreamError{ID: id, Code: "journal_unavailable"}
			}
		}
	}
	return e.fakeExecutions.Stream(ctx, owner, id, after, emit)
}

func pendingPeerWithUnreadableJournal(t *testing.T) (*harness, *unreadablePeerJournal, Participant, string) {
	t.Helper()
	h := newBareHarness(t)
	journal := &unreadablePeerJournal{fakeExecutions: h.executions, unreadable: make(chan struct{})}
	h.service.executions = journal
	startCodexPeerPair(h, func(f *fakeExecutions) { f.dispatchLost, f.failCancels = true, 1 })
	message := h.partnerMessage("pending-peer", "start the peer")
	h.eventually("a pending peer start with a reader", func() bool {
		a := h.storedParticipant(Peer)
		return a.ExecutionID != "" && a.PendingStart != nil && a.Wait != nil && a.Wait.Cause == waitUnresolved
	})
	// Let the reader attach and the first acceptance lookup see the pending execution.
	synctest.Wait()
	return h, journal, h.storedParticipant(Peer), message
}

func TestUnreadableJournalSettlesConfirmedStartRejectionBeforeExhaustion(t *testing.T) {
	for _, code := range []string{"invalid_process_spec", "capacity_exhausted"} {
		t.Run(code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, journal, a, _ := pendingPeerWithUnreadableJournal(t)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.processes[a.ExecutionID].record.ResourceState = "drained"
					f.dispatchLost = false
				})
				h.executions.rejectDispatch(a.ExecutionID, code)
				close(journal.unreadable)
				synctest.Wait()
				if journal.reads.Load() != 1 || h.exits(Peer) != 0 || h.eventSeq(agentStatus("", "output_incomplete")) != 0 {
					t.Fatalf("refusal did not settle on the first failed read:\n%s", h.describeEvents())
				}
				current := h.storedParticipant(Peer)
				if code == "capacity_exhausted" {
					if current.Wait == nil || current.Wait.Cause != waitCapacity || current.ExecutionID != "" || len(current.Restarts) != 0 {
						t.Fatalf("capacity refusal did not settle into a wait: %+v\n%s", current, h.describeEvents())
					}
					return
				}
				if h.eventSeq(func(e Event) bool {
					return e.Role == Peer && e.ExecutionID == a.ExecutionID && agentStatus("", "start_failed")(e) && e.Data["code"] == code
				}) == 0 {
					t.Fatalf("no refusal event with the stored code:\n%s", h.describeEvents())
				}
			})
		})
	}
}

func TestUnreadableJournalSettlesAnEndedExecutionThatReallyStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, journal, a, _ := pendingPeerWithUnreadableJournal(t)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			p := f.processes[a.ExecutionID]
			started, code := h.clock.Now(), 7
			p.record.StartedAt, p.record.ExitCode = &started, &code
			f.retainResources, f.holdResources = true, true
		})
		h.executions.end(a.ExecutionID, 7)
		close(journal.unreadable)
		synctest.Wait()
		if journal.reads.Load() != 1 || h.exits(Peer) != 0 || h.storedParticipant(Peer).PendingStart == nil {
			t.Fatalf("settled a started execution before the journal retries:\n%s", h.describeEvents())
		}
		h.eventually("journal retries exhausted", func() bool { return h.exits(Peer) == 1 })
		if journal.reads.Load() != readerTerminalRetries {
			t.Fatalf("journal reads = %d, want %d", journal.reads.Load(), readerTerminalRetries)
		}
		starts := h.processEvents(Peer, a.Generation)
		if len(starts) != 1 || starts[0].ExecutionID != a.ExecutionID || h.storedParticipant(Peer).PendingStart != nil {
			t.Fatalf("confirmed process did not settle its start exactly once: %+v\n%s", starts, h.describeEvents())
		}
		if exits := h.statuses(Peer, "exited"); len(exits) != 1 || exits[0].ExecutionID != a.ExecutionID || exits[0].Data["exit_code"] != 7 || exits[0].Data["reason"] != "output_incomplete" {
			t.Fatalf("lost journal exit = %+v\n%s", exits, h.describeEvents())
		}
		if current := h.storedParticipant(Peer); !slices.Equal(current.Retiring, []string{a.ExecutionID}) {
			t.Fatalf("surviving resources were discarded: %v", current.Retiring)
		}
	})
}

func TestUnreadableJournalKeepsUnconfirmedInputUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.attached(Primary)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			started := h.clock.Now()
			f.processes[id].record.StartedAt = &started
			f.silent = map[string]bool{"turn/start": true}
		})
		const input = "input with no receipt"
		message, err := h.send("unreadable-receipt", Primary, input)
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("written once with no receipt", func() bool {
			return h.writesOf(id, input) == 1 && h.messageState(message.ID) == MessageSending
		})

		h.executions.reconnect("fake-runtime")
		synctest.Wait()
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.fatalStreams = readerTerminalRetries })
		h.executions.end(id, 7)
		h.eventually("the message outcome was settled", func() bool { return h.messageState(message.ID) == MessageUnknown })
		if reason := h.message(message.ID).StateReason; reason == nil {
			t.Fatal("unknown message has no reason")
		} else if *reason != "output_incomplete" {
			t.Fatalf("unknown message reason = %q, want output_incomplete", *reason)
		}
		h.eventually("the replacement started", func() bool {
			next := h.storedParticipant(Primary)
			return next.ExecutionID != "" && next.ExecutionID != id && next.State == AgentReady
		})
		if old, replacement := h.writesOf(id, input), h.writesOf(h.executionOf(Primary), input); old != 1 || replacement != 0 {
			t.Fatalf("input written %d times to the ended process and %d to its replacement", old, replacement)
		}
	})
}

func TestCapacityRefusalSupersedesAnUnreadableJournalRestart(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "capacity wait"
		if stop {
			name = "conversation stop"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, journal, a, message := pendingPeerWithUnreadableJournal(t)
				h.onRunner(func(r *runner) {
					for range restartBudget {
						r.spendRestart(r.conv.Participant(Peer))
					}
					r.save()
				})
				restarts := h.storedParticipant(Peer).Restarts
				close(journal.unreadable)
				synctest.Wait()
				current := h.storedParticipant(Peer)
				if current.Ending == nil || current.Ending.Reason != "output_unreadable" || h.ended(a.ExecutionID) {
					t.Fatalf("provisional restart was not saved before cancellation took effect: %+v", current.Ending)
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.slowCancels, f.holdResources = true, true
					f.processes[a.ExecutionID].record.ResourceState = "retained"
				})
				if stop {
					if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
						t.Fatal(err)
					}
				}
				h.executions.rejectDispatch(a.ExecutionID, "capacity_exhausted")
				time.Sleep(streamRetryMin)
				synctest.Wait()
				current = h.storedParticipant(Peer)
				if current.Ending != nil || !slices.Equal(current.Restarts, restarts) || !slices.Equal(current.Retiring, []string{a.ExecutionID}) {
					t.Fatalf("terminal capacity refusal lost ownership or changed restart accounting: %+v\n%s", current, h.describeEvents())
				}
				if stop {
					if current.State != AgentStopped || current.Wait != nil {
						t.Fatalf("capacity refusal overrode Stop: %+v\n%s", current, h.describeEvents())
					}
					return
				}
				if current.Wait == nil || current.Wait.Cause != waitCapacity || current.ExecutionID != "" ||
					current.Generation != a.Generation || h.messageState(message) != MessageAccepted || h.exits(Peer) != 0 {
					t.Fatalf("capacity refusal changed accepted input or left the capacity wait: %+v\n%s", current, h.describeEvents())
				}
			})
		})
	}
}

func TestUnreadableJournalPreservesWhoEndedAnUndispatchedExecution(t *testing.T) {
	for _, name := range []string{"unexpected", "runner requested"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, journal, a, message := pendingPeerWithUnreadableJournal(t)
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.slowCancels, f.failCancels = true, 0
				})
				requested := name == "runner requested"
				wantReason, wantReads := "start_failed", 1
				if requested {
					close(journal.unreadable)
					synctest.Wait()
					if ending := h.storedParticipant(Peer).Ending; ending == nil || ending.Reason != "output_unreadable" {
						t.Fatalf("runner did not request the cancellation: %+v", ending)
					}
					wantReason, wantReads = "output_unreadable", 2
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					p := f.processes[a.ExecutionID]
					p.ended, p.record.Status = true, execution.StateCanceled
					p.record.Reason, p.record.ResourceState = "canceled_before_dispatch", "retained"
					f.holdResources = true
				})
				if requested {
					time.Sleep(streamRetryMin)
				} else {
					close(journal.unreadable)
				}
				synctest.Wait()
				current := h.storedParticipant(Peer)
				if journal.reads.Load() != int32(wantReads) || current.State != AgentRestarting || current.StateReason != wantReason ||
					len(current.Restarts) != 1 || current.Ending != nil || current.Wait != nil || h.messageState(message) != MessageAccepted {
					t.Fatalf("after %s cancellation: reads = %d, participant = %+v\n%s", name, journal.reads.Load(), current, h.describeEvents())
				}
				failedStart := h.eventSeq(func(e Event) bool {
					return e.Role == Peer && e.ExecutionID == a.ExecutionID && agentStatus("", "start_failed")(e) && e.Data["code"] == "canceled_before_dispatch"
				})
				if (failedStart != 0) == requested || h.exits(Peer) != 0 || h.eventSeq(agentStatus("", "output_incomplete")) != 0 {
					t.Fatalf("wrong diagnosis for %s cancellation:\n%s", name, h.describeEvents())
				}
			})
		})
	}
}

func TestCanceledBeforeDispatchIsDiagnosedWithoutAnExit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		started, stop bool
	}{
		{name: "before dispatch"},
		{name: "process actually ran", started: true},
		{name: "conversation stop", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBareHarness(t)
			logs := &lockedBuffer{}
			h.useLogger(logs)
			a := pendingPeerReader(h)
			if tc.stop {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
				if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
			}
			state := execution.StreamState{ID: a.ExecutionID, Status: execution.StateCanceled, Reason: "canceled_before_dispatch", ResourceState: "drained"}
			if tc.started {
				started := h.clock.Now()
				state.StartedAt = &started
			}
			h.onRunner(func(r *runner) {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					p := f.processes[a.ExecutionID]
					p.ended, p.record.Status, p.record.Reason = true, state.Status, state.Reason
					p.record.StartedAt, p.record.ResourceState = state.StartedAt, state.ResourceState
					f.dispatchLost = false
				})
				r.processEnded(Peer, a.Generation, state)
			})
			if tc.started {
				h.eventually("the process exit was published after the sandbox lookup", func() bool {
					return len(h.statuses(Peer, "exited")) != 0
				})
			}
			refused := h.eventSeq(func(e Event) bool {
				return e.Role == Peer && e.ExecutionID == a.ExecutionID && agentStatus("", "start_failed")(e) && e.Data["code"] == "canceled_before_dispatch"
			})
			exits := h.statuses(Peer, "exited")
			switch {
			case tc.stop:
				if refused != 0 || len(exits) != 0 || h.storedParticipant(Peer).State != AgentStopped {
					t.Fatalf("the ordinary stop did not take precedence:\n%s", h.describeEvents())
				}
			case tc.started:
				if refused != 0 || len(exits) != 1 || exits[0].ExecutionID != a.ExecutionID {
					t.Fatalf("a process that ran was not recorded as exited:\n%s", h.describeEvents())
				}
			default:
				if refused == 0 || len(exits) != 0 || len(h.storedParticipant(Peer).Restarts) != 1 {
					t.Fatalf("cancel before dispatch changed the exit or restart accounting:\n%s", h.describeEvents())
				}
			}
			for _, log := range logs.records(t) {
				if !tc.started && log["msg"] == "conversation participant exited" && log["execution_id"] == a.ExecutionID {
					t.Fatalf("false exit warning: %v", log)
				}
			}
		})
	}
}

func TestProcessExitKeepsAValidUTF8StderrTail(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	want := strings.Repeat("x", stderrTailLimit-1)
	h.executions.push(first, "stderr", "λ"+want)
	h.executions.end(first, 1)
	h.eventually("stored exit", func() bool { return len(h.statuses(Primary, "exited")) == 1 })
	exit := h.statuses(Primary, "exited")[0]
	tail, _ := exit.Data["stderr_tail"].(string)
	if !utf8.ValidString(tail) || tail != want {
		t.Errorf("stored tail is valid=%v and has %d bytes, want the complete %d-byte suffix", utf8.ValidString(tail), len(tail), len(want))
	}
	printed, err := json.Marshal(exit.Wire())
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(printed, &wire); err != nil || wire.Data["stderr_tail"] != want || wire.Data["stderr_tail_truncated"] != true {
		t.Fatalf("wire did not preserve the valid tail: %v, %v", wire.Data["stderr_tail"] == want, err)
	}
}

func TestProcessExitOmitsAnEmptyStderrTailAfterUTF8Alignment(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first := h.executionOf(Primary)
	h.executions.push(first, "stderr", "λ"+strings.Repeat(" ", stderrLimit-1))
	h.executions.end(first, 1)
	h.eventually("stored exit", func() bool { return len(h.statuses(Primary, "exited")) == 1 })
	exit := h.statuses(Primary, "exited")[0]
	if _, present := exit.Data["stderr_tail"]; present {
		t.Fatalf("stored exit contains an empty stderr tail: %+v", exit)
	}
	if _, present := exit.Wire().Data["stderr_tail"]; present {
		t.Fatalf("wire exit contains an empty stderr tail: %+v", exit.Wire())
	}
}

func TestCrashedCodexTurnKeepsItsGenerationAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, want         string
		confirmed, changed bool
	}{
		{"confirmed", `{"effort":"high","model":"gpt-6.2-sol"}`, true, false},
		{"unknown", `{}`, false, false},
		{"spec changed", `{"effort":"high","model":"gpt-6.2-sol"}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			first := h.executionOf(Primary)
			const turnID = "crashed-turn"
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.Confirmed = Confirmation{}
				if tc.confirmed {
					model, effort := "gpt-6.2-sol", "high"
					a.Confirmed.Model, a.Confirmed.Effort = &model, &effort
				}
				r.turnStarted(Primary, observation{turnID: turnID, turn: &turnObservation{Kind: "user"}})
				if tc.changed {
					a.Spec.Model, a.Spec.Effort = "gpt-6.2-astra", "medium"
				}
			})
			h.executions.end(first, 1)
			h.eventually("lost turn", func() bool { return h.eventSeq(turnCompleted(turnID)) != 0 })
			for _, e := range h.eventsOf(EventAgentTurn) {
				if !turnCompleted(turnID)(e) {
					continue
				}
				author, err := json.Marshal(e.Wire().Data["author_selection"])
				if err != nil || string(author) != tc.want || e.ExecutionID != first || e.Data["status"] != "lost" {
					t.Fatalf("lost turn author = %s, want %s (err %v), event %+v", author, tc.want, err, e)
				}
			}
		})
	}
}
