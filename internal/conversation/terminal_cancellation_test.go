package conversation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestCancellationSettlesThroughTheExecutionStream(t *testing.T) {
	for _, test := range []struct {
		name, runtimeReason, frameReason      string
		laggingRecord, started, recordedStart bool
	}{
		{name: "confirmed cancellation", runtimeReason: "canceled_before_dispatch", frameReason: "canceled_before_dispatch"},
		{name: "cancellation ahead of record", runtimeReason: "canceled_before_dispatch", frameReason: "canceled_before_dispatch", laggingRecord: true},
		{name: "older runtime"},
		{name: "process really started", runtimeReason: "user_requested", started: true, laggingRecord: true},
		{name: "durable start contradicts runtime", runtimeReason: "canceled_before_dispatch", recordedStart: true, laggingRecord: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, logs, streams, a := pendingPeerCancellation(t, false)
				streams.runtime.reason = test.runtimeReason
				if test.started {
					started := h.clock.Now()
					streams.runtime.startedAt = &started
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					if test.recordedStart {
						started := h.clock.Now()
						f.processes[a.ExecutionID].record.StartedAt = &started
					}
				})
				attachPendingPeerCancellation(h, streams, a.ExecutionID)
				if !test.laggingRecord {
					confirmPeerCancellation(h, a.ExecutionID)
				}
				close(streams.runtime.terminal)
				synctest.Wait()
				if frame := streams.terminal.Load(); frame == nil || frame.Reason != test.frameReason || frame.ResourceState != "drained" {
					t.Errorf("live terminal frame = %+v, want reason %q and drained resources", frame, test.frameReason)
				}
				if test.laggingRecord && h.executions.process(a.ExecutionID).record.Status != execution.StateCanceling {
					t.Fatal("the execution record changed before the terminal frame was applied")
				}
				if streams.readAttempts.Load() != 1 || streams.runtime.opens.Load() != 1 || peerCancels(h, a.ExecutionID) != 0 {
					t.Fatalf("terminal frame was followed by another read or a cancel: %s", h.describeEvents())
				}
				current := h.storedParticipant(Peer)
				if current.Ending != nil || len(current.Retiring) != 0 || len(current.Restarts) != 1 {
					t.Fatalf("terminal frame did not settle using its resource evidence: %+v", current)
				}
				failures, exits := peerStartFailures(h, a.ExecutionID), h.statuses(Peer, "exited")
				if test.frameReason != "" {
					if failures != 1 || len(exits) != 0 {
						t.Fatalf("pre-dispatch cancellation was not reported exactly once: %s", h.describeEvents())
					}
					for _, row := range logs.records(t) {
						if row["execution_id"] == a.ExecutionID && row["state"] == "exited" {
							t.Fatalf("pre-dispatch cancellation produced an exit warning: %v", row)
						}
					}
				} else if failures != 0 || len(exits) != 1 || exits[0].ExecutionID != a.ExecutionID || exits[0].Data["reason"] != "process_exited" {
					t.Fatalf("runtime cancellation changed the ordinary exit: %s", h.describeEvents())
				}
				if test.started && len(h.processEvents(Peer, a.Generation)) != 1 {
					t.Fatal("the terminal evidence did not settle the real start")
				}
			})
		})
	}
}

func TestDurableCancellationSettlesThroughTheExecutionStream(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, logs, streams, a := pendingPeerCancellation(t, false)
				if stop {
					stopWithPeerCancellationPending(h)
				}
				confirmPeerCancellation(h, a.ExecutionID)
				close(streams.ready)
				synctest.Wait()
				if frame := streams.terminal.Load(); streams.runtime.opens.Load() != 0 || frame == nil || frame.Reason != "canceled_before_dispatch" {
					t.Fatalf("missing record-backed terminal frame: %+v", frame)
				}
				assertPeerCancellation(h, logs, a.ExecutionID, stop)
			})
		})
	}
}

func TestSavedStopUsesTheDrainedTerminalFrame(t *testing.T) {
	for _, holdSlots := range []bool{false, true} {
		t.Run(fmt.Sprintf("journal_full=%t", holdSlots), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkStoppedWithDrainedFrame(t, holdSlots) })
		})
	}
}

func checkStoppedWithDrainedFrame(t *testing.T, holdSlots bool) {
	t.Helper()
	h, _, streams, a := pendingPeerCancellation(t, false)
	primary := h.executionOf(Primary)
	streams.runtime.reason = "canceled_before_dispatch"
	attachPendingPeerCancellation(h, streams, a.ExecutionID)
	stopWithPeerCancellationPending(h)
	cancels := peerCancels(h, a.ExecutionID)
	if cancels != 1 || h.stored().StopStatus != StatusStopped {
		t.Fatal("expected a saved Stop waiting for terminal evidence")
	}

	// Queue the peer's end while the runner waits. Fill the slots before
	// the Stop can finish, including the slot the terminal reader freed.
	paused, resume := make(chan struct{}), make(chan struct{})
	releaseRunner := sync.OnceFunc(func() { close(resume) })
	defer releaseRunner()
	h.onRunner(func(r *runner) {
		r.post(t.Context(), func() { close(paused); <-resume })
	})
	<-paused
	close(streams.runtime.terminal)
	synctest.Wait()
	if streams.terminal.Load() == nil {
		t.Fatal("the peer's terminal frame was not read")
	}
	if holdSlots {
		releaseReaders := holdAllJournalSlots(t, streams.service, primary)
		defer releaseReaders()
	}
	confirmPeerCancellation(h, a.ExecutionID)
	h.executions.drain(a.ExecutionID)
	h.executions.end(primary, 0)
	releaseRunner()
	time.Sleep(streamRetryMin)
	synctest.Wait()
	if h.stored().Status != StatusStopped || h.exits(Peer) != 0 || peerStartFailures(h, a.ExecutionID) != 0 {
		t.Fatalf("saved Stop did not settle from the first terminal frame: %s", h.describeEvents())
	}
	if peerCancels(h, a.ExecutionID) != cancels || streams.readAttempts.Load() != 1 {
		t.Fatal("the peer was canceled or attached again after its terminal frame")
	}
}

func holdAllJournalSlots(t *testing.T, service *execution.Service, id string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var readers sync.WaitGroup
	release := func() { cancel(); readers.Wait() }
	t.Cleanup(release)
	// Each stream holds a real slot while its synchronous callback is blocked.
	for range 1024 {
		opened := make(chan error, 1)
		readers.Go(func() {
			err := service.Stream(ctx, "owner", id, 0, func(execution.StreamFrame) error {
				opened <- nil
				<-ctx.Done()
				return ctx.Err()
			})
			if ctx.Err() == nil {
				opened <- err
			}
		})
		if err := <-opened; err != nil {
			var capacity *execution.StreamError
			if !errors.As(err, &capacity) || capacity.Code != "reader_capacity" {
				t.Fatalf("opening a blocking journal reader: %v", err)
			}
			return release
		}
	}
	t.Fatal("journal capacity was not reached")
	return release
}

func TestAcceptanceSettlesCancellationWhileReaderCapacityIsUnavailable(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, logs, streams, a := pendingPeerCancellation(t, true)
				close(streams.ready)
				synctest.Wait()
				if streams.capacityRejections.Load() < 1 {
					t.Fatal("the first reader did not hit reader capacity")
				}
				if stop {
					stopWithPeerCancellationPending(h)
				}
				confirmPeerCancellation(h, a.ExecutionID)
				time.Sleep(streamRetryMin)
				synctest.Wait()
				if streams.capacityRejections.Load() < 2 {
					t.Fatal("reader capacity was not held through the confirmation")
				}
				h.housekeep(1)
				if stop {
					current := h.storedParticipant(Peer)
					if current.Ending == nil || current.Ending.Action != endStop || h.exits(Peer) != 0 ||
						len(current.Restarts) != 0 || h.eventSeq(agentStatus("", "start_failed")) != 0 {
						t.Fatalf("capacity-blocked reader replaced the saved Stop: %+v", current)
					}
					return
				}
				assertPeerCancellation(h, logs, a.ExecutionID, false)
			})
		})
	}
}

func TestCreateReportsAConfirmedCancellationBeforeDispatch(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBareHarness(t)
				terminal := &canceledCreate{fakeExecutions: h.executions, resume: resume}
				h.service.executions = terminal
				request := h.createRequest("claude", "claude")
				request.Peer = nil
				var err error
				h.pair, err = h.service.Create(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				h.startParticipants()
				if resume {
					h.attached(Primary)
					if _, err := h.send("start-session", Primary, "open the native conversation"); err != nil {
						t.Fatal(err)
					}
					h.eventually("native conversation started", func() bool { return h.storedParticipant(Primary).ConversationStarted })
					h.executions.end(h.executionOf(Primary), 1)
				}
				synctest.Wait()
				canceledID := terminal.id
				if canceledID == "" || h.eventSeq(func(e Event) bool {
					return e.Role == Primary && e.ExecutionID == canceledID &&
						agentStatus("", "start_failed")(e) && e.Data["code"] == "canceled_before_dispatch"
				}) == 0 {
					t.Fatalf("the Create result did not settle the cancellation (execution %q)", canceledID)
				}
				state, restarts := AgentUnavailable, 0
				if resume {
					state, restarts = AgentRestarting, 2 // the actual exit and the canceled resume
				}
				current := h.storedParticipant(Primary)
				if current.State != state || len(current.Restarts) != restarts || !slices.Equal(current.Retiring, []string{canceledID}) {
					t.Fatalf("canceled Create changed its replacement policy or lost ownership: %+v", current)
				}
			})
		})
	}
}

func pendingPeerCancellation(t *testing.T, noCapacity bool) (*harness, *lockedBuffer, *peerCancellationStreams, Participant) {
	t.Helper()
	h := newBareHarness(t)
	logs := &lockedBuffer{}
	h.useLogger(logs)
	runtime := &cancellationRuntime{terminal: make(chan struct{})}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sandboxes, err := session.NewService(cancellationSessions{}, runtime, struct{ session.Provisioner }{}, struct{ session.ImageResolver }{})
	if err != nil {
		t.Fatal(err)
	}
	executions, err := execution.NewService(cancellationRecords{fake: h.executions}, sandboxes, runtime, 1, logger)
	if err != nil {
		t.Fatal(err)
	}
	streams := &peerCancellationStreams{
		fakeExecutions: h.executions, service: executions, runtime: runtime,
		ready: make(chan struct{}), noCapacity: noCapacity,
	}
	h.service.executions = streams
	startCodexPeerPair(h, func(f *fakeExecutions) { f.dispatchLost = true })
	h.partnerMessage("canceled-peer", "start the peer")
	h.eventually("pending peer execution", func() bool {
		a := h.storedParticipant(Peer)
		return a.ExecutionID != "" && a.Wait != nil && a.Wait.Cause == waitUnresolved
	})
	h.onRunner(func(*runner) {}) // Wait for attach and the initial acceptance check after the save.
	return h, logs, streams, h.storedParticipant(Peer)
}

func stopWithPeerCancellationPending(h *harness) {
	h.t.Helper()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
	if _, err := h.service.Stop(h.t.Context(), "owner", h.pair.ID); err != nil {
		h.t.Fatal(err)
	}
}

func attachPendingPeerCancellation(h *harness, streams *peerCancellationStreams, id string) {
	h.t.Helper()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		p := f.processes[id]
		p.record.Status, p.record.RuntimeIncarnation = execution.StateCanceling, "incarnation"
	})
	close(streams.ready)
	h.attached(Peer)
}

func confirmPeerCancellation(h *harness, id string) {
	storeUndispatchedCancellation(h.executions, id)
}

func peerStartFailures(h *harness, id string) int {
	var failures int
	for _, e := range h.eventsOf(EventAgentStatus) {
		if e.Role == Peer && e.ExecutionID == id && e.Data["reason"] == "start_failed" && e.Data["code"] == "canceled_before_dispatch" {
			failures++
		}
	}
	return failures
}

func peerCancels(h *harness, id string) int {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	var count int
	for _, canceled := range h.executions.cancels {
		if canceled == id {
			count++
		}
	}
	return count
}

func assertPeerCancellation(h *harness, logs *lockedBuffer, id string, stop bool) {
	h.t.Helper()
	failures := peerStartFailures(h, id)
	current := h.storedParticipant(Peer)
	if h.exits(Peer) != 0 || current.Ending != nil || !slices.Equal(current.Retiring, []string{id}) {
		h.t.Fatalf("cancellation produced an exit, left an ending, or lost its resources: %+v", current)
	}
	for _, row := range logs.records(h.t) {
		if row["execution_id"] == id && row["state"] == "exited" {
			h.t.Fatalf("cancellation produced an exit warning: %v", row)
		}
	}
	if stop {
		if failures != 0 || current.State != AgentStopped || len(current.Restarts) != 0 {
			h.t.Fatalf("cancellation overrode Stop: %+v", current)
		}
		return
	}
	if failures != 1 || current.State != AgentRestarting || current.StateReason != "start_failed" ||
		current.Wait != nil || len(current.Restarts) != 1 {
		h.t.Fatalf("confirmed cancellation did not settle the start: failures = %d, participant = %+v", failures, current)
	}
	if !slices.ContainsFunc(h.stored().Inbox, func(entry InboxEntry) bool { return entry.To == Peer && entry.State == MessageAccepted }) {
		h.t.Fatal("cancellation dropped the peer's accepted input")
	}
}
