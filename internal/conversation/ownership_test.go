package conversation

import (
	"context"
	"testing"
	"time"
)

// newFailedHandshakeHarness creates a pair whose Codex peer refuses
// thread/start (a final failure, never retried) and whose first
// cancellation is not accepted: the failed handshake leaves a live process
// behind.
func newFailedHandshakeHarness(t *testing.T) (*harness, string) {
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse, f.failCancels = refusedThreadStart(), 1 })
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	h.startParticipants()
	h.waitAgents(AgentReady, AgentUnavailable)
	failed := h.executionOf(Peer)
	if h.ended(failed) {
		t.Fatal("the refused cancellation must leave the process running")
	}
	return h, failed
}

func TestStopCancelsAProcessLeftByAFailedHandshake(t *testing.T) {
	h, failed := newFailedHandshakeHarness(t)
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if !h.ended(failed) {
		t.Fatalf("the stopped pair left %s running", failed)
	}
}

func TestARestartedAgentKeepsOwningTheProcessOfAFailedHandshake(t *testing.T) {
	h, failed := newFailedHandshakeHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse = nil })
	if _, err := h.send(freshKey(), Peer, "try again"); err != nil {
		t.Fatal(err)
	}
	// The start waits for the retiring process; housekeeping reaps it.
	h.eventually("replaced", func() bool {
		h.onRunner(func(r *runner) { r.housekeeping() })
		return h.executionOf(Peer) != failed && h.snapshot().View(Peer).State.Accepting()
	})
	h.onRunner(func(r *runner) { r.housekeeping() })
	if !h.ended(failed) || len(h.stored().View(Peer).Retiring) != 0 {
		t.Fatalf("housekeeping must cancel the replaced %s: ended=%v retiring=%v", failed, h.ended(failed), h.stored().View(Peer).Retiring)
	}
}

// A definitive terminal Create replay identifies the old generation before
// V1 replaces it. Local recovery retains its input and restart budget.
func TestReplayedCodexCreateReportsTerminalEvidence(t *testing.T) {
	for _, outcome := range []string{"rejected", "exited"} {
		t.Run(outcome, func(t *testing.T) {
			h := codexPeerPair(t, func(*fakeExecutions) {})
			logs := &lockedBuffer{}
			h.useProductionLogger(logs)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.lostCreateAcks = 1
				if outcome == "rejected" {
					f.runtimeFull = "invalid_process_spec"
				} else {
					started := h.clock.Now()
					f.startedAt, f.createEnded = &started, true
				}
				f.onCreate = func(id string) {
					f.mu.Lock()
					defer f.mu.Unlock()
					if outcome == "exited" {
						code := 1
						f.processes[id].record.ExitCode = &code
					}
					f.startedAt, f.createEnded, f.runtimeFull, f.onCreate = nil, false, "", nil
				}
			})
			message := h.partnerMessage("r1", "for the peer")
			h.eventually("delivered", func() bool {
				h.housekeep(1)
				return h.deliveredMessage(message) == 1
			})
			executions := h.codexExecutions()
			if len(executions) != 2 || len(h.storedParticipant(Peer).Restarts) != 0 {
				t.Fatalf("replayed terminal attempt changed the retry policy: %v\n%s", executions, h.describeEvents())
			}
			assertReplayedCodexDiagnostic(t, h, logs, executions[0], outcome)
		})
	}
}

func assertReplayedCodexDiagnostic(t *testing.T, h *harness, logs *lockedBuffer, id, outcome string) {
	t.Helper()
	state, reason, key := "starting", "start_failed", "code"
	var eventValue, logValue any = "invalid_process_spec", "invalid_process_spec"
	if outcome == "exited" {
		state, reason, key, eventValue, logValue = "exited", "process_exited", "exit_code", 1, float64(1)
	}
	events := h.statuses(Peer, state)
	var seq uint64
	for _, e := range events {
		if e.Generation == 1 && e.ExecutionID == id && e.Data["reason"] == reason && e.Data[key] == eventValue {
			seq = e.Seq
		}
	}
	if seq == 0 || (outcome == "rejected" && h.exits(Peer) != 0) {
		t.Fatalf("missing replay evidence for %s:\n%s", id, h.describeEvents())
	}
	for _, record := range logs.records(t) {
		if record["role"] == "peer" && record["execution_id"] == id && record["generation"] == float64(1) &&
			record["state"] == state && record["reason"] == reason && record[key] == logValue {
			return
		}
	}
	t.Fatalf("replay warning missing: %s", logs.String())
}

func TestRecoveredCodexExitIsRecordedOnceWhileItsResourcesDrain(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) {
		f.silent = map[string]bool{"initialize": true}
		f.retainResources, f.holdResources = true, true
		started := time.Now()
		f.startedAt = &started
	})
	logs := &lockedBuffer{}
	h.useProductionLogger(logs)
	h.attached(Primary)
	h.partnerMessage("r1", "for the peer")
	h.eventually("Codex initialize", func() bool {
		return h.storedParticipant(Peer).ExecutionID != ""
	})
	id := h.executionOf(Peer)
	h.restartAfter(func() {
		h.executions.end(id, 1)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			code := 1
			f.processes[id].record.ExitCode = &code
		})
	})
	h.eventually("exit recorded", func() bool { return h.exits(Peer) != 0 })
	h.restart()
	h.housekeep(1)
	view := h.snapshot().Snapshot().Participants[Peer.index()]
	exits := h.statuses(Peer, "exited")
	if len(exits) != 1 || exits[0].ExecutionID != id || exits[0].Generation != 1 || exits[0].Data["exit_code"] != 1 || view.Process != nil || view.Selection != nil {
		t.Fatalf("recovered exit %v, view %+v", exits, view)
	}
	if stored := h.storedParticipant(Peer); !stored.ProcessEnded || len(stored.Retiring) != 1 || stored.Retiring[0] != id || len(stored.Restarts) != 0 {
		t.Fatalf("retirement must still own %s: %+v", id, stored)
	}
	warnings := 0
	for _, log := range logs.records(t) {
		if log["state"] == "exited" && log["execution_id"] == id {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("expected one exit warning for %s, got %d", id, warnings)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdResources, f.retainResources = false, false })
	h.executions.drain(id)
	h.eventually("stopped after the resource drain", func() bool {
		if r := h.runner(); r != nil {
			_ = r.call(context.Background(), func() error { r.housekeeping(); return nil })
		}
		return h.stored().Status == StatusStopped
	})
}

func TestReplayedClaudeResumeRefusalNeedsNoReader(t *testing.T) {
	h := newSoloHarness(t, "claude")
	first, err := h.send(freshKey(), Primary, "open a native conversation")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("opened", func() bool {
		return h.deliveredMessage(first.ID) == 1 && h.snapshot().View(Primary).State == AgentReady && h.storedParticipant(Primary).ConversationStarted
	})
	h.tick(time.Hour)
	h.eventually("idle", func() bool { return h.storedParticipant(Primary).State == AgentIdle })
	detach := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.detach, f.lostCreateAcks, f.runtimeFull = detach, 1, "invalid_process_spec"
		f.onCreate = func(string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.runtimeFull, f.onCreate = "", nil
		}
	})
	message, err := h.send(freshKey(), Primary, "resume the native conversation")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("lost Create acknowledgment", func() bool {
		wait := h.storedParticipant(Primary).Wait
		return wait != nil && wait.Cause == waitUnresolved
	})
	h.housekeep(1)
	if h.eventSeq(func(e Event) bool {
		return e.Type == EventAgentStatus && e.Role == Primary && e.Generation == 2 && e.ExecutionID == "exec-2" &&
			e.Data["reason"] == "start_failed" && e.Data["code"] == "invalid_process_spec"
	}) == 0 || h.exits(Primary) != 0 || len(h.storedParticipant(Primary).Restarts) != 1 {
		t.Fatalf("resume refusal was not settled from the replay record:\n%s", h.describeEvents())
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.detach = nil })
	close(detach)
	h.eventually("delivered by the replacement", func() bool { return h.deliveredMessage(message.ID) == 1 })
}
