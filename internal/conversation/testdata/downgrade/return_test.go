package conversation

// The newer release starts again on what the deployed one saved of a
// pending retry (import_test.go, old-saved-restart): from a release before
// boundary 6 its marker and phase are gone, so it is a plain restart now,
// finished like one; from a later one it is still the retry. And on what
// it saved of a waiting start (old-saved-wait): the wait is
// gone, the start is one of unknown outcome, and its wait is shown again;
// The executions it wrote back are covered by old-saved-room. If the older
// release dropped turn data on save (old-saved-turn-data-*), the totals
// come back incomplete rather than restarting at zero. The Codex running
// sum provides no baseline for the next turn.

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

func TestNewerReleaseFinishesWhatTheDeployedOneSaved(t *testing.T) {
	dir := handoffDir(t)
	flag, err := os.ReadFile(dir + "/old-knows-retry")
	if err != nil {
		t.Fatal(err)
	}
	oldKnowsRetry := string(flag) == "true"
	if flag, err = os.ReadFile(dir + "/old-knows-wait"); err != nil {
		t.Fatal(err)
	}
	configFlag, err := os.ReadFile(dir + "/old-knows-configurations")
	if err != nil {
		t.Fatal(err)
	}
	kept := string(configFlag) == "true"
	// A release without recent configurations drops the fields on save.
	// Otherwise the newly active conversation was recorded on activation,
	// while the stopped one still owes its write until housekeeping runs.
	for _, c := range []struct {
		name     string
		status   Status
		recorded bool
		writes   int
	}{
		{"old-saved-recent-owed", StatusStopped, false, 1},
		{"old-saved-recent-provisioning", StatusActive, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := loadHandoff(t, dir, c.name)
				if (h.pair.Configuration != nil) != kept || (h.pair.SucceededAt != nil) != kept || h.pair.ConfigurationRecorded != (kept && c.recorded) || h.pair.Status != c.status {
					t.Fatalf("saved by the deployed release: %+v", h.pair)
				}
				h.startHandoff()
				synctest.Wait()
				time.Sleep(2 * housekeepingPeriod)
				synctest.Wait()
				// The handoff carries the conversation, not the recent list.
				wantWrites := 0
				if kept {
					wantWrites = c.writes
				}
				entries, err := h.service.RecentConfigurations(context.Background(), h.pair.OwnerID)
				if err != nil || len(entries) != wantWrites || h.repo.configurationWrites != wantWrites {
					t.Fatalf("recent = %+v %v, writes %d", entries, err, h.repo.configurationWrites)
				}
				if wantWrites == 1 && (entries[0].ConversationID != h.pair.ID || !entries[0].SucceededAt.Equal(*h.pair.SucceededAt)) {
					t.Fatalf("wrong success recorded: %+v", entries[0])
				}
				if s := h.stored(); s.Status != c.status || (s.SucceededAt != nil) != kept || s.ConfigurationRecorded != kept {
					t.Fatalf("after: %+v", s)
				}
			})
		})
	}
	t.Run("old-saved-wait", func(t *testing.T) {
		if string(flag) == "true" {
			t.Skip("the deployed release stores this wait itself (boundary 7)")
		}
		synctest.Test(t, func(t *testing.T) {
			h := loadHandoff(t, dir, "old-saved-wait")
			peer := h.pair.View(Peer)
			if peer.Wait != nil || len(peer.StartArgv) == 0 || peer.ExecutionID != "" || peer.State != AgentRestarting {
				t.Fatalf("saved by the deployed release: %+v", peer)
			}
			var id string
			for _, e := range h.pair.Inbox {
				if e.To == Peer {
					id = e.ID
				}
			}
			h.executions.createRefusal = execution.ErrSandboxNotReady
			before, _ := h.peerProcesses()
			w := h.watchPeer()
			h.startHandoff()
			synctest.Wait()
			time.Sleep(2 * housekeepingPeriod)
			synctest.Wait()
			if wait := h.snapshot().Snapshot().Participants[Peer.index()].Waiting; wait == nil || wait.Cause != waitSandbox || h.droppedMessage(id) {
				t.Fatalf("the wait is not shown again: %+v, dropped %v", wait, h.droppedMessage(id))
			}
			h.executions.mu.Lock()
			h.executions.createRefusal = nil
			h.executions.mu.Unlock()
			time.Sleep(housekeepingPeriod)
			synctest.Wait()
			h.eventually("message delivered", func() bool { return h.deliveredTo(id) == 1 })
			synctest.Wait()
			all, running := h.peerProcesses()
			if len(running) != 1 || len(all) != len(before)+2 || h.providerWrites(id) != 1 {
				t.Fatalf("running %v of %v (before %v), written %d", running, all, before, h.providerWrites(id))
			}
			w.check(t, 2)
			if peer := h.stored().View(Peer); peer.Wait != nil || len(peer.Restarts) != 1 {
				t.Fatalf("after: wait %+v, restarts %v", peer.Wait, peer.Restarts)
			}
			p := h.executions.process(running[0])
			if resumes := inputsWithMethod(t, p, "thread/resume"); len(resumes) != 1 || len(inputsWithMethod(t, p, "thread/start")) != 0 ||
				resumes[0]["params"].(map[string]any)["threadId"] != "thread-1" {
				t.Fatalf("%s did not resume thread-1: %v", running[0], resumes)
			}
		})
	})
	// Boundary 8: the execution the newer release stored of a start the
	// runtime refused for room keeps its code through a handoff by the
	// deployed release (modelled like the store's $set), so the newer
	// release finds that refusal on its replay and waits for room: no
	// failed start, no restart.
	t.Run("old-saved-room", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := loadHandoff(t, dir, "old-saved-room")
			peer := h.pair.View(Peer)
			key := fmt.Sprintf("pair-%s-%s-%d", h.pair.ID, Peer, peer.Generation)
			var rejected execution.Record
			for _, pid := range h.executions.order {
				if r := h.executions.processes[pid].record; r.IdempotencyKey == key {
					rejected = r
				}
			}
			if !rejected.RuntimeCapacityRejected() || len(peer.StartArgv) == 0 || peer.ExecutionID != "" {
				t.Fatalf("saved by the deployed release: %+v, peer %+v", rejected, peer)
			}
			var id string
			for _, e := range h.pair.Inbox {
				if e.To == Peer {
					id = e.ID
				}
			}
			h.executions.runtimeFull = "capacity_exhausted"
			before, _ := h.peerProcesses()
			h.startHandoff()
			synctest.Wait()
			if wait := h.stored().View(Peer).Wait; wait == nil || wait.Cause != waitCapacity || h.droppedMessage(id) {
				t.Fatalf("not waiting for room: %+v, dropped %v", wait, h.droppedMessage(id))
			}
			if all, _ := h.peerProcesses(); !slices.Equal(all, before) {
				t.Fatalf("started again at once: %v (before %v)", all, before)
			}
			h.executions.mu.Lock()
			h.executions.runtimeFull = ""
			h.executions.mu.Unlock()
			h.clock.Add(housekeepingPeriod)
			time.Sleep(2 * housekeepingPeriod)
			synctest.Wait()
			h.eventually("message delivered", func() bool { return h.deliveredTo(id) == 1 })
			if peer := h.stored().View(Peer); peer.Wait != nil || len(peer.Restarts) != 1 || h.providerWrites(id) != 1 {
				t.Fatalf("after: %+v, written %d", peer, h.providerWrites(id))
			}
		})
	})
	// A stop the deployed release may have left stopping (import_test.go,
	// room-dispatch-stopping): the newer release reads the execution to its
	// end and stops, with nothing new started.
	t.Run("old-saved-stopping", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := loadHandoff(t, dir, "old-saved-stopping")
			before, _ := h.peerProcesses()
			h.startHandoff()
			synctest.Wait()
			time.Sleep(3 * housekeepingPeriod)
			synctest.Wait()
			h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
			if all, running := h.peerProcesses(); !slices.Equal(all, before) || len(running) != 0 {
				t.Fatalf("processes %v running %v (before %v)", all, running, before)
			}
		})
	})
	synctest.Test(t, func(t *testing.T) {
		h := loadHandoff(t, dir, "old-saved-restart")
		peer := h.pair.View(Peer)
		if oldKnowsRetry {
			if peer.Ending == nil || !peer.Ending.retry() || peer.Ending.Phase != "thread_resume" || peer.StatePhase != "thread_resume" {
				t.Fatalf("saved by the deployed release: ending %+v, state_phase %q", peer.Ending, peer.StatePhase)
			}
		} else if peer.Ending == nil || peer.Ending.Action != endRestart || peer.Ending.Retry || peer.Ending.Phase != "" || peer.StatePhase != "" {
			t.Fatalf("saved by the deployed release: ending %+v, state_phase %q", peer.Ending, peer.StatePhase)
		}
		var id string
		for _, e := range h.pair.Inbox {
			if e.To == Peer {
				id = e.ID
			}
		}
		before, _ := h.peerProcesses()
		w := h.watchPeer()
		h.startHandoff()
		synctest.Wait()
		h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
		h.eventually("message delivered", func() bool { return h.deliveredTo(id) == 1 })
		synctest.Wait()
		all, running := h.peerProcesses()
		if len(running) != 1 || slices.Contains(before, running[0]) || len(all) != len(before)+1 {
			t.Fatalf("running %v of %v (before %v)", running, all, before)
		}
		w.check(t, 1)
		if n := h.providerWrites(id); n != 1 {
			t.Fatalf("message %s written to the provider %d times", id, n)
		}
		p := h.executions.process(running[0])
		if resumes := inputsWithMethod(t, p, "thread/resume"); len(resumes) != 1 || len(inputsWithMethod(t, p, "thread/start")) != 0 ||
			resumes[0]["params"].(map[string]any)["threadId"] != "thread-1" {
			t.Fatalf("%s did not resume thread-1: %v", running[0], resumes)
		}
		// A plain restart counts its restart at the end, as after an exit; a
		// retry counted it already.
		restarts := map[bool]int{false: 2, true: 1}[oldKnowsRetry]
		if peer := h.stored().View(Peer); len(peer.Restarts) != restarts || h.droppedMessage(id) {
			t.Fatalf("restarts %v (want %d), dropped %v", peer.Restarts, restarts, h.droppedMessage(id))
		}
		exited := h.statuses(Peer, "exited")
		if len(exited) == 0 || (exited[len(exited)-1].Data["reason"] == "handshake_timeout") != oldKnowsRetry {
			t.Fatalf("the end was read wrong (old knows the retry: %v): %v", oldKnowsRetry, exited)
		}
	})
	// codex-open: the Codex turn the newer release saved open, ended and
	// saved by the deployed release: what it advanced is gone with it.
	for name, kind := range map[string]string{agents.Claude: agents.Claude, agents.Codex: agents.Codex, "codex-open": agents.Codex} {
		t.Run("old-saved-turn-data-"+name, func(t *testing.T) {
			flag, err := os.ReadFile(dir + "/old-knows-turn-data")
			if err != nil {
				t.Fatal(err)
			}
			if string(flag) == "true" {
				t.Skip("the deployed release keeps the turn data itself")
			}
			synctest.Test(t, func(t *testing.T) {
				h := loadHandoff(t, dir, "old-saved-turn-data-"+name)
				if a := h.pair.View(Primary); a.Totals != nil || a.LastTurn != nil || a.UsageMark != nil || a.TurnUsage != nil || a.Generation != 1 {
					t.Fatalf("saved by the deployed release: %+v %+v %+v", a.Totals, a.LastTurn, a.UsageMark)
				}
				// The thread's running sum went on: two responses before the
				// handoff (the deployed release's fake reports none).
				h.executions.codexUsage = true
				h.executions.threadResponses["thread-1"] = 2
				h.startHandoff()
				synctest.Wait()
				all := providerMetrics(kind)
				h.attached(Primary)
				snapshot := h.primarySnapshot()
				if snapshot.LastTurn != nil {
					t.Fatalf("last turn = %+v", snapshot.LastTurn)
				}
				sameTotals(t, snapshot.UsageTotals, Usage{}, all)
				end := h.userTurn("back on the newer release")
				synctest.Wait()
				snapshot = h.primarySnapshot()
				if snapshot.LastTurn == nil || snapshot.LastTurn.TurnID != end.TurnID {
					t.Fatalf("last turn = %+v", snapshot.LastTurn)
				}
				if kind == agents.Claude {
					sameTotals(t, snapshot.UsageTotals, claudeSum(1), all)
					return
				}
				if end.Data["usage"] != nil || !slices.Equal(snapshot.LastTurn.UsageIncomplete, all) {
					t.Fatalf("turn without a base = %v", end.Data)
				}
				sameTotals(t, snapshot.UsageTotals, Usage{}, all)
				h.userTurn("again")
				synctest.Wait()
				sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(1), all)
				if stored := h.storedParticipant(Primary); stored.Totals == nil || !slices.Equal(stored.Totals.Incomplete, all) {
					t.Fatalf("stored totals = %+v", stored.Totals)
				}
			})
		})
	}
}
