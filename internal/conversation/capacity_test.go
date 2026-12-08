package conversation

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// A start the runtime rejects
// because it is full is stored by the execution service as failed,
// start_rejected, and a repeat of its key returns that record. Such a
// start waits like any the sandbox cannot take now: what the participant
// is owed stays accepted, no restart is counted, and every attempt is a
// new generation, at a growing delay.

// exits counts role's agent.status events of a process's end.
func (h *harness) exits(role Role) int {
	return h.countEvents(func(e Event) bool {
		return e.Type == EventAgentStatus && e.Role == role && e.Data["state"] == "exited"
	})
}

func TestStartTheRuntimeRefusesForCapacityWaits(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "resource_capacity_exhausted" })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("waiting", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.Wait != nil && stored.Wait.Cause == waitCapacity
			})
			stored := h.storedParticipant(Primary)
			since := stored.Wait.Since
			if stored.State != AgentRestarting || stored.StateReason != "process_exited" || len(stored.StartArgv) != 0 || stored.ExecutionID != "" || len(stored.Restarts) != 1 {
				t.Fatalf("waiting participant = %+v", stored)
			}
			sent, err := h.send(freshKey(), Primary, "while the runtime is full")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			// Attempts at a delay that doubles from 5 s to a minute: one
			// failed execution each, nothing published, nothing counted.
			events, processEvents, attempts := len(h.events()), len(h.eventsOf(EventAgentProcess)), []time.Duration{}
			start, created := h.clock.Now(), len(h.executions.order)
			for range 60 { // 300 s
				h.tick(housekeepingPeriod)
				if n := len(h.executions.order); n != created {
					created = n
					attempts = append(attempts, h.clock.Now().Sub(start))
				}
			}
			want := []time.Duration{5 * time.Second, 15 * time.Second, 35 * time.Second, 75 * time.Second, 135 * time.Second, 195 * time.Second, 255 * time.Second}
			if len(attempts) != len(want) {
				t.Fatalf("attempts at %v, want %v", attempts, want)
			}
			for i := range want {
				if attempts[i] != want[i] {
					t.Fatalf("attempts at %v, want %v", attempts, want)
				}
			}
			stored = h.storedParticipant(Primary)
			if len(stored.Restarts) != 1 || !stored.Wait.Since.Equal(since) || stored.State != AgentRestarting || stored.StateReason != "process_exited" {
				t.Fatalf("after the attempts: %+v", stored)
			}
			if len(h.events()) != events || h.messageState(id) != MessageAccepted || h.exits(Primary) != 1 {
				t.Fatalf("attempts published %d events, %d exits; message %s\n%s", len(h.events())-events, h.exits(Primary), h.messageState(id), h.describeEvents())
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "" })
			for range 12 {
				h.tick(housekeepingPeriod)
			}
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			processes := h.eventsOf(EventAgentProcess)
			if len(processes) != processEvents+1 || processes[processEvents].Generation != 3+len(attempts) || processes[processEvents].ExecutionID != h.executionOf(Primary) {
				t.Fatalf("confirmed processes across the refused attempts: %v", processes)
			}
			entered, left := h.waitEvents(Primary)
			if len(entered) != 1 || len(left) != 1 || entered[0].Data["waiting"].(map[string]any)["cause"] != waitCapacity {
				t.Fatalf("wait events: entered %v, left %v", entered, left)
			}
			if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.Restarts) != 1 || len(stored.Retiring) != 0 || h.exits(Primary) != 1 {
				t.Fatalf("after the wait: %+v, exits %d", stored, h.exits(Primary))
			}
		})
	}
}

func TestDeferredNonCapacityRejectionReportsFailedStartBeforeRetry(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.dispatchLost = true })
	logs := &lockedBuffer{}
	h.useLogger(logs)
	h.attached(Primary)
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = detach })
	message := h.partnerMessage("r1", "for the peer")
	h.eventually("runtime confirmation pending", func() bool {
		a := h.storedParticipant(Peer)
		return a.Wait != nil && a.Wait.Cause == waitUnresolved && a.ExecutionID != ""
	})
	first := h.executionOf(Peer)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = false })
	h.executions.rejectDispatch(first, "invalid_process_spec")
	h.housekeep(1)
	if h.snapshot().View(Peer).ExecutionID == first || h.messageState(message) != MessageAccepted {
		t.Fatalf("confirmed refusal still needed its journal reader:\n%s", h.describeEvents())
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = nil })
	close(detach)
	h.eventually("restarted after rejection", func() bool {
		h.housekeep(1)
		return h.deliveredMessage(message) == 1
	})
	if h.exits(Peer) != 0 || len(h.storedParticipant(Peer).Restarts) != 1 {
		t.Fatalf("rejection and restart:\n%s", h.describeEvents())
	}
	refused := h.eventSeq(func(e Event) bool {
		return e.Type == EventAgentStatus && e.Role == Peer && e.Generation == 1 && e.ExecutionID == first &&
			e.Data["reason"] == "start_failed" && e.Data["code"] == "invalid_process_spec" && e.Data["exit_code"] == nil && e.Data["waiting"] == nil
	})
	_, left := h.waitEvents(Peer)
	if refused == 0 || len(left) != 1 || left[0].Generation != 1 || left[0].Seq >= refused {
		t.Fatalf("rejection event missing:\n%s", h.describeEvents())
	}
	found := false
	for _, record := range logs.records(t) {
		if record["state"] == "ready" && record["reason"] == "start_failed" {
			t.Fatalf("warning attributed a failure to the ready replacement: %v", record)
		}
		if record["generation"] == float64(1) && record["execution_id"] == first && record["reason"] == "start_failed" &&
			record["code"] == "invalid_process_spec" && record["exit_code"] == nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("rejection warning missing:\n%s", logs.String())
	}
}

type staleReaderContextKey struct{}

type staleReaderExecutions struct{ Executions }

func (e staleReaderExecutions) Stream(ctx context.Context, owner, id string, after uint64, emit func(execution.StreamFrame) error) error {
	if ctx.Value(staleReaderContextKey{}) == nil {
		return e.Executions.Stream(ctx, owner, id, after, emit)
	}
	for _, frame := range []execution.StreamFrame{
		{Kind: "gap", Gap: &execution.StreamGap{MissingFrom: 1, MissingThrough: 1}},
		{Kind: "output", Output: &execution.Event{Stream: "stdout", Sequence: 2, Data: base64Encode([]byte("{\n"))}},
		{Kind: "caught_up", State: &execution.StreamState{Status: execution.StateRunning, RuntimeIncarnation: "old-runtime"}},
	} {
		if err := emit(frame); err != nil {
			return err
		}
	}
	return errors.New("old runtime connection lost")
}

func TestStaleReaderCallbacksDoNotStrandACapacityWait(t *testing.T) {
	for _, action := range []string{"retry", "stop"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBareHarness(t)
				h.service.executions = staleReaderExecutions{h.executions}
				detach := make(chan struct{})
				startCodexPeerPair(h, func(f *fakeExecutions) { f.detach, f.dispatchLost = detach, true })
				message := h.partnerMessage("r1", "for the peer")
				h.eventually("runtime confirmation pending", func() bool {
					a := h.storedParticipant(Peer)
					return a.Wait != nil && a.Wait.Cause == waitUnresolved && a.ExecutionID != ""
				})
				participant := h.storedParticipant(Peer)
				old, err := h.executions.Lookup(t.Context(), "owner", participant.ExecutionID)
				if err != nil || old.Status != execution.StateDispatching {
					t.Fatalf("reader's lookup = %s, %v", old.Status, err)
				}
				h.executions.rejectDispatch(old.ID, "capacity_exhausted")
				// Apply the refusal first, then drive frames and a reconnect from
				// the same generation and execution through the read loop.
				h.onRunner(func(r *runner) {
					r.checkAcceptance(Peer)
					r.readerFailed(Peer, participant.Generation, old.ID, "execution_not_found", old, nil, false)
				})
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), staleReaderContextKey{}, true))
				defer cancel()
				go h.runner().read(ctx, Peer, participant.Generation, old.ID, 0)
				synctest.Wait() // the frames and reconnect ran, the reader waits to retry
				cancel()
				stored := h.storedParticipant(Peer)
				if stored.Generation != participant.Generation || stored.Wait == nil || stored.Wait.Cause != waitCapacity ||
					stored.Ending != nil || stored.ExecutionID != "" || stored.Stream != nil || stored.Cursor != participant.Cursor || h.messageState(message) != MessageAccepted {
					t.Fatalf("capacity wait after stale reader callbacks: %+v\n%s", stored, h.describeEvents())
				}
				for _, event := range h.events() {
					if event.Role == Peer && (event.Type == EventAgentStream || event.Type == EventAgentOutputGap) {
						t.Fatalf("refused execution produced an output event: %+v", event)
					}
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach, f.dispatchLost = nil, false })
				close(detach)
				if action == "retry" {
					h.tick(housekeepingPeriod)
					h.eventually("delivered by the next attempt", func() bool { return h.deliveredMessage(message) == 1 })
					if view := h.snapshot().View(Peer); view.Generation != participant.Generation+1 || h.exits(Peer) != 0 {
						t.Fatalf("replacement = %+v\n%s", view, h.describeEvents())
					}
				}
				if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
			})
		})
	}
}

func TestClaudeResumeRejectedBeforeStartKeepsTheRestartBudget(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	logs := &lockedBuffer{}
	h.useLogger(logs)
	first, err := h.send(freshKey(), Primary, "open a native conversation")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("opened", func() bool {
		return h.deliveredMessage(first.ID) == 1 && h.snapshot().View(Primary).ConversationStarted
	})
	h.idleBoth(61 * time.Minute)
	const code = "invalid_process_spec"
	var accepted []string
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.runtimeFull = code
		f.onCreate = func(_ string) {
			for _, entry := range h.stored().Inbox {
				if entry.To == Primary && entry.State == MessageAccepted {
					accepted = append(accepted, entry.ID)
				}
			}
		}
	})
	message, err := h.send(freshKey(), Primary, "resume the native conversation")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("restart budget exhausted", func() bool {
		h.housekeep(1)
		a := h.storedParticipant(Primary)
		return a.State == AgentUnavailable && a.StateReason == "restart_budget_exhausted" && h.messageState(message.ID) == MessageFailed
	})
	if h.exits(Primary) != 0 || len(h.storedParticipant(Primary).Restarts) != restartBudget {
		t.Fatalf("resume refusal invented an exit or changed the restart budget:\n%s", h.describeEvents())
	}
	for _, e := range h.events() {
		if e.Role == Primary && e.Generation > 1 && (e.Type == EventAgentProcess || e.Type == EventAgentStatus && e.Data["state"] == "ready") {
			t.Fatalf("refused resume announced a process: %+v", e)
		}
	}
	h.executions.mu.Lock()
	attempts := append([]string(nil), h.executions.order[2:]...)
	var writes int
	for _, id := range attempts {
		writes += h.executions.inputCalls[id]
	}
	h.executions.mu.Unlock()
	if len(attempts) != restartBudget+1 || writes != 0 {
		t.Fatalf("refused resumes %v received %d writes", attempts, writes)
	}
	var acceptedDuringAttempts []string
	h.onRunner(func(*runner) { acceptedDuringAttempts = slices.Clone(accepted) })
	if len(acceptedDuringAttempts) != len(attempts) || slices.ContainsFunc(acceptedDuringAttempts, func(id string) bool { return id != message.ID }) {
		t.Fatalf("message %s must stay accepted in every attempt: %v", message.ID, acceptedDuringAttempts)
	}
	records := logs.records(t)
	for i, id := range attempts {
		generation := i + 2
		if h.eventSeq(func(e Event) bool {
			return e.Type == EventAgentStatus && e.Role == Primary && e.Generation == generation && e.ExecutionID == id &&
				e.Data["reason"] == "start_failed" && e.Data["code"] == code
		}) == 0 || !slices.ContainsFunc(records, func(record map[string]any) bool {
			return record["generation"] == float64(generation) && record["execution_id"] == id &&
				record["reason"] == "start_failed" && record["code"] == code
		}) {
			t.Fatalf("missing refusal diagnostic for %s at generation %d", id, generation)
		}
	}
}

// A start the runtime rejects for another reason is a failed start, as
// before: only the runtime's capacity codes make a start wait.
func TestOtherStartRejectionStillFails(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "invalid_process_spec" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unavailable", func() bool { return h.snapshot().View(Primary).State == AgentUnavailable })
	if stored := h.storedParticipant(Primary); stored.StateReason != "start_failed" || stored.Wait != nil {
		t.Fatalf("participant = %+v", stored)
	}
	status := h.statuses(Primary, "unavailable")
	if len(status) != 1 || status[0].ExecutionID != "exec-2" || status[0].Data["execution_id"] != "exec-2" || status[0].Data["code"] != "invalid_process_spec" {
		t.Fatalf("stored rejection = %v", status)
	}
}

// A start whose dispatch answer was lost is stored but not confirmed by
// the runtime: it is owned, nothing is written to it and a Codex handshake
// does not begin until it runs; if the runtime then rejects it for
// capacity, it never ran: no exit, no restart (even at a spent budget),
// and the start waits.
func TestStartWithALostDispatchAnswerWaitsForTheRuntime(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		for _, outcome := range []string{"admitted", "rejected"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				h := newSoloHarness(t, kind)
				// Two exits restart as usual; the third restart spends the
				// budget's last restart.
				for range restartBudget - 1 {
					previous := h.executionOf(Primary)
					h.executions.end(previous, 1)
					h.eventually("restarted", func() bool {
						v := h.snapshot().View(Primary)
						return v.State == AgentReady && v.ExecutionID != previous
					})
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = true })
				h.executions.end(h.executionOf(Primary), 1)
				h.eventually("awaiting acceptance", func() bool {
					stored := h.storedParticipant(Primary)
					return stored.Wait != nil && stored.Wait.Cause == waitUnresolved && stored.ExecutionID != ""
				})
				pending := h.storedParticipant(Primary).ExecutionID
				view := h.snapshot().Snapshot().Participants[Primary.index()]
				if view.ExecutionID != pending || view.Process != nil || view.Selection != nil {
					t.Fatalf("unconfirmed execution displayed as a process: %+v", view)
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = false })
				sent, err := h.send(freshKey(), Primary, "before the runtime confirmed the start")
				id := sent.ID
				if err != nil {
					t.Fatal(err)
				}
				h.housekeep(3)
				h.executions.mu.Lock()
				written := h.executions.inputCalls[pending]
				h.executions.mu.Unlock()
				if written != 0 || h.messageState(id) != MessageAccepted || len(h.storedParticipant(Primary).Restarts) != restartBudget {
					t.Fatalf("before the runtime confirmed it: %d writes, message %s, %+v", written, h.messageState(id), h.storedParticipant(Primary))
				}
				if outcome == "rejected" {
					h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
					h.executions.rejectDispatch(pending, "capacity_exhausted")
					h.eventually("waiting for room", func() bool {
						stored := h.storedParticipant(Primary)
						return stored.Wait != nil && stored.Wait.Cause == waitCapacity
					})
					h.tick(housekeepingPeriod)
					h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "" })
					for range 4 {
						h.tick(housekeepingPeriod)
					}
				} else {
					h.executions.admit(pending)
					h.housekeep(1)
				}
				h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
				view = h.snapshot().Snapshot().Participants[Primary.index()]
				if view.Process == nil || view.Selection == nil || view.Process.ExecutionID != view.ExecutionID || view.Selection.ExecutionID != view.ExecutionID {
					t.Fatalf("confirmed process missing from snapshot: %+v", view)
				}
				stored := h.storedParticipant(Primary)
				if stored.Wait != nil || len(stored.Restarts) != restartBudget || stored.State == AgentUnavailable || h.exits(Primary) != restartBudget {
					t.Fatalf("after: %+v, exits %d\n%s", stored, h.exits(Primary), h.describeEvents())
				}
			})
		}
	}
}

// Stop ends a start that waits for room: the rejected execution is
// confirmed gone and nothing of the participant runs.
func TestStopEndsAWaitForRoom(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitCapacity })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.pair.ID != "" && h.snapshot().Status == StatusStopped })
	if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.Retiring) != 0 || len(stored.StartArgv) != 0 {
		t.Fatalf("stopped participant = %+v", stored)
	}
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	for _, id := range h.executions.order {
		if !h.executions.processes[id].ended {
			t.Fatalf("%s runs after the stop", id)
		}
	}
}

// Across a Manager restart: a start that waits for room starts again at
// once in the next Manager (its delay was in memory) and waits again while
// the runtime is full; a start the runtime has not confirmed stays owned
// and gets nothing written (Claude continues it once it runs; a Codex
// process cannot be continued and is replaced). No restart is counted.
func TestWaitForRoomAcrossAManagerRestart(t *testing.T) {
	for _, c := range []struct {
		kind     string
		dispatch bool
	}{{"claude", false}, {"codex", false}, {"claude", true}, {"codex", true}} {
		t.Run(c.kind+map[bool]string{true: " dispatch lost"}[c.dispatch], func(t *testing.T) {
			h := newSoloHarness(t, c.kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.runtimeFull = map[bool]string{false: "capacity_exhausted"}[c.dispatch]
				f.dispatchLost = c.dispatch
			})
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
			pending := h.storedParticipant(Primary).ExecutionID
			sent, err := h.send(freshKey(), Primary, "across")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = false })
			before := len(h.executions.order)
			h.restart()
			h.housekeep(2)
			stored := h.storedParticipant(Primary)
			h.executions.mu.Lock()
			written := h.executions.inputCalls[pending]
			h.executions.mu.Unlock()
			switch {
			case !c.dispatch:
				// Started again at once, refused again: one more failed execution.
				if stored.Wait == nil || stored.Wait.Cause != waitCapacity || len(h.executions.order) != before+1 {
					t.Fatalf("after the restart: %+v, executions %v", stored, h.executions.order)
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "" })
				h.tick(housekeepingPeriod)
			case c.kind == "claude":
				if stored.Wait == nil || stored.ExecutionID != pending || written != 0 || len(h.executions.order) != before {
					t.Fatalf("after the restart: %+v, %d writes, executions %v", stored, written, h.executions.order)
				}
				h.executions.admit(pending)
				h.housekeep(1)
			default:
				// Replaced: the unconfirmed execution is canceled first.
				if !h.ended(pending) {
					t.Fatalf("%s not retired", pending)
				}
			}
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			if stored := h.storedParticipant(Primary); stored.Wait != nil || len(stored.Restarts) != 1 {
				t.Fatalf("after: %+v", stored)
			}
		})
	}
}

// The save of the next generation's intent fails at its retry: no Create
// runs and nothing is dropped; once a save succeeds the attempt runs once
// and the message is delivered once.
func TestFailedSaveOfARetryForRoomDropsNothing(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitCapacity })
	sent, err := h.send(freshKey(), Primary, "while the store fails")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	generation, created := h.storedParticipant(Primary).Generation, len(h.executions.order)
	h.fault(func(m *memoryRepository, f *fakeExecutions) {
		f.runtimeFull = ""
		m.failReplace = func(c Conversation) bool { return c.Participant(Primary).Generation > generation }
	})
	h.tick(housekeepingPeriod)
	h.tick(housekeepingPeriod)
	if len(h.executions.order) != created || h.messageState(id) != MessageAccepted || h.snapshot().View(Primary).State == AgentUnavailable {
		t.Fatalf("with the save failing: executions %v (had %d), message %s, %+v", h.executions.order, created, h.messageState(id), h.snapshot().View(Primary))
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.tick(housekeepingPeriod)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
	if len(h.executions.order) != created+1 || len(h.storedParticipant(Primary).Restarts) != 1 {
		t.Fatalf("after: executions %v (had %d), %+v", h.executions.order, created, h.storedParticipant(Primary))
	}
}

// The same across a Manager restart and after a release of held
// resources: the next generation's start is in a batch there too, so a
// failed save of its intent is retried and drops nothing.
func TestFailedSaveOfAStartAfterRecoveryOrReleaseDropsNothing(t *testing.T) {
	for _, c := range []string{"manager restart", "resources released"} {
		t.Run(c, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			if c == "manager restart" {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
			} else {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
			}
			ended := h.executionOf(Primary)
			h.executions.end(ended, 1)
			h.eventually("waiting", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.State == AgentRestarting && (stored.Wait != nil || len(stored.Retiring) == 1)
			})
			sent, err := h.send(freshKey(), Primary, "while the store fails")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			generation, created := h.storedParticipant(Primary).Generation, len(h.executions.order)
			h.fault(func(m *memoryRepository, f *fakeExecutions) {
				f.runtimeFull, f.holdResources = "", false
				m.failReplace = func(c Conversation) bool { return c.Participant(Primary).Generation > generation }
			})
			if c == "manager restart" {
				h.restart()
			} else {
				h.executions.drain(ended)
			}
			h.housekeep(2)
			if len(h.executions.order) != created || h.messageState(id) != MessageAccepted || h.snapshot().View(Primary).State == AgentUnavailable {
				t.Fatalf("with the save failing: executions %v (had %d), message %s, %+v", h.executions.order, created, h.messageState(id), h.snapshot().View(Primary))
			}
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			h.housekeep(1)
			h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
			if len(h.executions.order) != created+1 || len(h.storedParticipant(Primary).Restarts) != 1 {
				t.Fatalf("after: executions %v (had %d), %+v", h.executions.order, created, h.storedParticipant(Primary))
			}
		})
	}
}

// An unconfirmed execution that is canceled before it ran gets nothing
// written and is never ready; Stop during the wait for the runtime ends it.
func TestStartThatNeverRanGetsNothing(t *testing.T) {
	for _, c := range []string{"canceling", "stop"} {
		t.Run(c, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = true })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("awaiting", func() bool {
				return h.storedParticipant(Primary).ExecutionID != "" && h.storedParticipant(Primary).Wait != nil
			})
			pending := h.storedParticipant(Primary).ExecutionID
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = false })
			if _, err := h.send(freshKey(), Primary, "never written to it"); err != nil {
				t.Fatal(err)
			}
			if c == "stop" {
				if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.snapshot().Status == StatusStopped })
			} else {
				h.executions.mu.Lock()
				h.executions.processes[pending].record.Status = execution.StateCanceling
				h.executions.mu.Unlock()
				h.housekeep(3)
				if v := h.snapshot().View(Primary); v.State == AgentReady || v.ExecutionID != pending {
					t.Fatalf("a canceling execution was begun: %+v", v)
				}
			}
			h.executions.mu.Lock()
			written := h.executions.inputCalls[pending]
			h.executions.mu.Unlock()
			if written != 0 || !h.ended(pending) && c == "stop" {
				t.Fatalf("%s: %d writes, ended %v", pending, written, h.ended(pending))
			}
		})
	}
}

// A Codex start whose execution the runtime has not confirmed is replaced
// after a Manager restart, and the start goes on waiting: no waiting null
// between, the wait's start time kept, though the next Create is refused
// for room.
func TestUnconfirmedCodexStartIsReplacedWithoutEndingTheWait(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = true })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("awaiting", func() bool {
		return h.storedParticipant(Primary).ExecutionID != "" && h.storedParticipant(Primary).Wait != nil
	})
	since := h.storedParticipant(Primary).Wait.Since
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.dispatchLost, f.runtimeFull = false, "capacity_exhausted"
	})
	h.clock.Add(time.Minute)
	h.restart()
	h.housekeep(2)
	stored := h.storedParticipant(Primary)
	if stored.Wait == nil || stored.Wait.Cause != waitCapacity || !stored.Wait.Since.Equal(since) {
		t.Fatalf("after the restart: wait %+v (since %s)", stored.Wait, since)
	}
	if _, left := h.waitEvents(Primary); len(left) != 0 {
		t.Fatalf("the wait ended between: %v", left)
	}
}

// A wait that ended starts its delay anew: the next wait for room tries
// again 5 s after its refusal, not after the minute the last one reached.
func TestNextWaitForRoomStartsItsDelayAnew(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
	for range 40 { // 200 s: the delay reaches a minute
		h.tick(housekeepingPeriod)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "" })
	h.eventually("started", func() bool {
		h.tick(housekeepingPeriod)
		return h.snapshot().View(Primary).State == AgentReady
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting again", func() bool { return h.storedParticipant(Primary).Wait != nil })
	created := len(h.executions.order)
	h.tick(housekeepingPeriod)
	if len(h.executions.order) != created+1 {
		t.Fatalf("no attempt 5 s after the new refusal: executions %v (had %d)", h.executions.order, created)
	}
}

// A replay that finds the attempt's execution rejected for room (its
// answer was lost) waits its delay like the refusal itself: no new attempt
// at once.
func TestReplayThatFindsARefusalForRoomWaitsItsDelay(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "capacity_exhausted" })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("waiting", func() bool { return h.storedParticipant(Primary).Wait != nil })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostCreateAcks = 1 })
	h.tick(housekeepingPeriod) // the attempt: rejected, its answer lost
	h.eventually("unresolved", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitUnresolved })
	created := len(h.executions.order)
	h.housekeep(1) // the replay finds the refusal
	if w := h.storedParticipant(Primary).Wait; w == nil || w.Cause != waitCapacity || len(h.executions.order) != created {
		t.Fatalf("after the replay: wait %+v, executions %v (had %d)", w, h.executions.order, created)
	}
}

// A stop saved without its Ending (the Ending's save failed) while the
// participant's start waits for the runtime: the next Manager stops it,
// reads that execution to its end and then stops the conversation, with
// nothing new started and nothing written.
func TestStopSavedWithoutItsEndingFinishesAfterARestart(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = true })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("awaiting", func() bool {
				return h.storedParticipant(Primary).ExecutionID != "" && h.storedParticipant(Primary).Wait != nil
			})
			pending, created := h.storedParticipant(Primary).ExecutionID, len(h.executions.order)
			h.fault(func(m *memoryRepository, f *fakeExecutions) {
				f.dispatchLost = false
				m.failReplace = func(c Conversation) bool { e := c.Participant(Primary).Ending; return e != nil && e.Action == endStop }
			})
			_, _ = h.service.Stop(context.Background(), "owner", h.pair.ID)
			h.service.Close()
			if stored := h.stored(); stored.StopStatus == "" || stored.Participant(Primary).Ending != nil {
				t.Fatalf("the window was not made: stop %q, ending %+v", stored.StopStatus, stored.Participant(Primary).Ending)
			}
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			h.restart()
			h.within(3*housekeepingPeriod, "stopped", func() bool { return h.stored().Status == StatusStopped })
			h.executions.mu.Lock()
			written := h.executions.inputCalls[pending]
			h.executions.mu.Unlock()
			if len(h.executions.order) != created || written != 0 || !h.ended(pending) {
				t.Fatalf("executions %v (had %d), %d writes, %s ended %v", h.executions.order, created, written, pending, h.ended(pending))
			}
		})
	}
}
