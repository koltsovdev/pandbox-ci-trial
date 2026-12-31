package conversation

// The deployed release's side of the downgrade check: it starts on what
// the newer release saved (export_test.go) with its own recovery, process
// ends, resource drain and Stop. Expected: nothing waits forever, no second
// peer process runs beside another, the waiting message is delivered once
// or dropped with a notice, and the peer's thread is resumed, not replaced.
// An accepted message with attachments is sent with its paths.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// knowsRetry: the deployed release reads the retry marker of a failed
// Codex start (boundary 6, 519de41c); before it (f30e052f) a retry is a
// plain restart. The expectations follow the release this file runs in.
var _, knowsRetry = reflect.TypeOf(Ending{}).FieldByName("Retry")

// knowsWait: the deployed release stores a start that waits (boundary 7,
// 9dcbfe2a): the wait states of boundary 7 are its own then, and only the
// states a later boundary changes are checked against it.
var _, knowsWait = reflect.TypeOf(Participant{}).FieldByName("Wait")

// knowsTurnData: the deployed release stores turn data; a
// release before it writes a document without the fields.
var _, knowsTurnData = reflect.TypeOf(Participant{}).FieldByName("Totals")

// Releases with the sandbox messenger answer both sandbox.send and sandbox.list.
var _, knowsMessenger = reflect.TypeOf(Conversation{}).FieldByName("Messenger")

// Only europa was handed over. The list must work, but io is no longer
// available. A release without the messenger ignores both requests.
func checkMessengerReplies(t *testing.T, p fakeProcess, before int) {
	t.Helper()
	replies := p.replies[before:]
	if !knowsMessenger {
		if len(replies) != 0 {
			t.Fatalf("unexpected messenger replies: %+v", replies)
		}
		return
	}
	// The fake started recording request IDs with the messenger. Restored
	// replies have no IDs, so match the two new replies in either order.
	ids := reflect.ValueOf(p).FieldByName("replied")
	if len(replies) != 2 || !ids.IsValid() || ids.Len() != 2 {
		t.Fatalf("want two messenger replies with request IDs, got %+v, IDs %v", replies, ids)
	}
	byID := make(map[string]execution.PeerDecision)
	for i, reply := range replies {
		byID[ids.Index(i).String()] = reply
	}
	if send := byID["after-rollback-1"]; send.OK || send.Code != "unknown_sandbox" {
		t.Fatalf("sandbox.send to absent io: %+v", byID)
	}
	if list := byID["after-rollback-2"]; !list.OK {
		t.Fatalf("sandbox.list: %+v", byID)
	}
}

// refuseCreates makes the runtime refuse every new Create with err, the
// way the deployed release's execution service would; nil lets them run.
func (h *harness) refuseCreates(err error) {
	h.executions.mu.Lock()
	h.executions.createRefusal = err
	h.executions.mu.Unlock()
}

// noticeOf counts the notices to the primary (the sender) that contain text.
func (h *harness) noticeOf(text string) int {
	n := 0
	for _, notice := range noticesTo(claudeInputs(h.t, h.executions.process(h.executionOf(Primary)))) {
		if strings.Contains(notice, text) {
			n++
		}
	}
	return n
}

// startedOnce: the waiting message reached the peer once, in one running
// process, none beside another, which opened its first thread.
func (h *harness) startedOnce(w *peerWatch, id string, before []string, added int) {
	h.t.Helper()
	h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
	h.eventually("message delivered", func() bool { return h.deliveredTo(id) == 1 })
	synctest.Wait()
	h.oneRunningPeer("ready")
	all, running := h.peerProcesses()
	if len(running) != 1 || slices.Contains(before, running[0]) || len(all) != len(before)+added {
		h.t.Fatalf("running %v of %v (before %v, want %d added)", running, all, before, added)
	}
	w.check(h.t, added)
	if n := h.providerWrites(id); n != 1 || h.droppedMessage(id) {
		h.t.Fatalf("message %s written %d times, dropped %v", id, n, h.droppedMessage(id))
	}
	p := h.executions.process(running[0])
	if starts, resumes := inputsWithMethod(h.t, p, "thread/start"), inputsWithMethod(h.t, p, "thread/resume"); len(starts) != 1 || len(resumes) != 0 {
		h.t.Fatalf("%s: thread/start %v, thread/resume %v", running[0], starts, resumes)
	}
}

// waitsUntilAdmitted: while Creates are refused nothing of the peer starts
// and the message stays; then they are admitted.
func (h *harness) waitsUntilAdmitted(id string, before []string) {
	h.t.Helper()
	time.Sleep(3 * housekeepingPeriod)
	synctest.Wait()
	if all, _ := h.peerProcesses(); !slices.Equal(all, before) || h.droppedMessage(id) || h.deliveredTo(id) != 0 {
		h.t.Fatalf("while refused: processes %v (before %v), dropped %v, delivered %d", all, before, h.droppedMessage(id), h.deliveredTo(id))
	}
	h.refuseCreates(nil)
	time.Sleep(housekeepingPeriod)
	synctest.Wait()
}

// handedPeer starts the deployed release on a saved state and returns the
// waiting message's ID, the peer's processes at the handoff and a watch of
// every peer process started after it.
func handedPeer(t *testing.T, name string, before func(h *harness)) (*harness, string, []string, *peerWatch) {
	h := loadHandoff(t, handoffDir(t), name)
	var id string
	for _, e := range h.pair.Inbox {
		if e.To == Peer {
			id = e.ID
		}
	}
	if id == "" {
		t.Fatalf("%s: no message to the peer", name)
	}
	if before != nil {
		before(h)
	}
	all, _ := h.peerProcesses()
	w := h.watchPeer()
	h.startHandoff()
	synctest.Wait()
	return h, id, all, w
}

// oneRunningPeer fails when two peer processes run at once.
func (h *harness) oneRunningPeer(what string) {
	h.t.Helper()
	if _, running := h.peerProcesses(); len(running) > 1 {
		h.t.Fatalf("%s: peer processes running together: %v\n%s", what, running, h.describeEvents())
	}
}

// resumedOnce: the peer is ready in a new process that resumed thread-1,
// after exactly added peer processes were created, none beside another;
// the message was written to the provider and delivered exactly once.
func (h *harness) resumedOnce(w *peerWatch, id string, before []string, added, restarts int) {
	h.t.Helper()
	h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
	h.eventually("message delivered", func() bool { return h.deliveredTo(id) == 1 })
	synctest.Wait()
	h.oneRunningPeer("ready")
	all, running := h.peerProcesses()
	if len(running) != 1 || slices.Contains(before, running[0]) || len(all) != len(before)+added {
		h.t.Fatalf("running %v of %v (before %v, want %d added)", running, all, before, added)
	}
	w.check(h.t, added)
	if n := h.providerWrites(id); n != 1 {
		h.t.Fatalf("message %s written to the provider %d times", id, n)
	}
	p := h.executions.process(running[0])
	if resumes, starts := inputsWithMethod(h.t, p, "thread/resume"), inputsWithMethod(h.t, p, "thread/start"); len(resumes) != 1 || len(starts) != 0 ||
		resumes[0]["params"].(map[string]any)["threadId"] != "thread-1" {
		h.t.Fatalf("%s did not resume thread-1: %v %v", running[0], resumes, starts)
	}
	if peer := h.stored().View(Peer); len(peer.Restarts) != restarts || peer.ConversationID != "thread-1" {
		h.t.Fatalf("restarts %v (want %d), thread %q", peer.Restarts, restarts, peer.ConversationID)
	}
	if h.droppedMessage(id) || h.deliveredTo(id) != 1 {
		h.t.Fatalf("message %s: dropped %v, delivered %d", id, h.droppedMessage(id), h.deliveredTo(id))
	}
}

// stopsAfterDrain: Stop ends the conversation once every peer process ended
// and its resources were drained, and no peer process starts after it.
func (h *harness) stopsAfterDrain(drain func()) {
	h.t.Helper()
	atStop, _ := h.peerProcesses()
	if _, err := h.service.Stop(context.Background(), h.pair.OwnerID, h.pair.ID); err != nil {
		h.t.Fatal(err)
	}
	time.Sleep(2 * housekeepingPeriod)
	synctest.Wait()
	if drain != nil {
		if h.snapshot().Status == StatusStopped {
			h.t.Fatalf("stopped before the resources drained")
		}
		drain()
		time.Sleep(2 * housekeepingPeriod)
		synctest.Wait()
	}
	h.eventually("stopped", func() bool { return h.snapshot().Status == StatusStopped })
	if all, running := h.peerProcesses(); len(running) != 0 || !slices.Equal(all, atStop) {
		h.t.Fatalf("peer processes after the stop: %v running %v (at the stop %v)", all, running, atStop)
	}
	if peer := h.stored().View(Peer); len(peer.Retiring) != 0 {
		h.t.Fatalf("stopped with retired executions left: %v", peer.Retiring)
	}
	for _, pid := range atStop {
		if state := h.executions.process(pid).record.ResourceState; !resourcesGone(state) {
			h.t.Fatalf("stopped while %s holds resources (%s)", pid, state)
		}
	}
}

func lastOf(ids []string) string { return ids[len(ids)-1] }

// skipOwnWait skips a case of a boundary-7 wait state when the deployed
// release stores such waits itself (knowsWait).
func skipOwnWait(t *testing.T) {
	t.Helper()
	if knowsWait {
		t.Skip("the deployed release stores this wait itself (boundary 7)")
	}
}

func TestDeployedReleaseFinishesTheNewerState(t *testing.T) {
	handoffDir(t)
	run := func(name string, test func(t *testing.T)) { t.Run(name, func(t *testing.T) { synctest.Test(t, test) }) }

	// Only releases that know recent configurations preserve their fields
	// when saving the whole conversation document.
	_, knowsConfigurations := reflect.TypeOf(Conversation{}).FieldByName("Configuration")
	if err := os.WriteFile(handoffDir(t)+"/old-knows-configurations", []byte(fmt.Sprint(knowsConfigurations)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"recent-owed", "recent-provisioning"} {
		run(name, func(t *testing.T) {
			h := loadHandoff(t, handoffDir(t), name)
			h.startHandoff()
			synctest.Wait()
			h.eventually("active", func() bool { return h.stored().Status == StatusActive })
			if name == "recent-owed" {
				if _, err := h.service.Stop(context.Background(), h.pair.OwnerID, h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
			}
			synctest.Wait()
			h.saveHandoff(handoffDir(t), "old-saved-"+name)
		})
	}
	// A pending retry reads as a plain restart: its process ends (the
	// cancellation is asked again), counts one more restart and restarts.
	run("retry-running", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "retry-running", nil)
		h.oneRunningPeer("after recovery")
		h.resumedOnce(w, id, before, 1, map[bool]int{false: 2, true: 1}[knowsRetry])
	})
	run("retry-running/stop", func(t *testing.T) {
		h, _, _, _ := handedPeer(t, "retry-running", func(h *harness) { h.executions.slowCancels = true })
		h.executions.mu.Lock()
		h.executions.slowCancels = false
		h.executions.mu.Unlock()
		h.stopsAfterDrain(nil)
	})
	run("retry-ended-unread", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "retry-ended-unread", nil)
		h.resumedOnce(w, id, before, 1, map[bool]int{false: 2, true: 1}[knowsRetry])
	})
	// With the budget spent a release that reads the retry as a plain
	// restart gives up at once: the peer is unavailable and the message
	// dropped, with a notice. One that knows the retry (its restart is
	// counted already) resumes.
	run("retry-running-budget", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "retry-running-budget", nil)
		if knowsRetry {
			h.resumedOnce(w, id, before, 1, restartBudget)
			return
		}
		h.eventually("peer unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
		h.eventually("message dropped", func() bool { return h.droppedMessage(id) })
		synctest.Wait()
		peer := h.stored().View(Peer)
		if peer.StateReason != "restart_budget_exhausted" || h.deliveredTo(id) != 0 {
			t.Fatalf("peer %s/%s, delivered %d", peer.State, peer.StateReason, h.deliveredTo(id))
		}
		if all, running := h.peerProcesses(); len(running) != 0 || !slices.Equal(all, before) {
			t.Fatalf("processes %v running %v (before %v)", all, running, before)
		}
		w.check(t, 0)
		if n := h.providerWrites(id); n != 0 {
			t.Fatalf("message %s written to the provider %d times", id, n)
		}
		var notices []string
		for _, notice := range noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary)))) {
			if strings.Contains(notice, "unavailable (restart budget exhausted)") {
				notices = append(notices, notice)
			}
		}
		if len(notices) != 1 {
			t.Fatalf("notices of the unavailable peer to the sender: %q", notices)
		}
	})
	// The retry's end applied, its resources held: nothing starts until
	// they drain, then one process resumes; no restart is counted.
	run("resources-held", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "resources-held", func(h *harness) { h.executions.retainResources, h.executions.holdResources = true, true })
		time.Sleep(2 * housekeepingPeriod)
		synctest.Wait()
		if all, _ := h.peerProcesses(); !slices.Equal(all, before) {
			t.Fatalf("a process started before the resources drained: %v", all)
		}
		h.executions.mu.Lock()
		h.executions.holdResources = false
		h.executions.mu.Unlock()
		h.executions.drain(lastOf(before))
		time.Sleep(housekeepingPeriod)
		synctest.Wait()
		h.resumedOnce(w, id, before, 1, 1)
	})
	run("resources-held/stop", func(t *testing.T) {
		h, _, before, _ := handedPeer(t, "resources-held", func(h *harness) { h.executions.retainResources, h.executions.holdResources = true, true })
		h.stopsAfterDrain(func() {
			h.executions.mu.Lock()
			h.executions.holdResources = false
			h.executions.mu.Unlock()
			h.executions.drain(lastOf(before))
		})
	})
	// The next start saved, its Create unanswered: the deployed release
	// replays it; an execution it got is retired, the next one resumes.
	run("half-start-unsent/none", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "half-start-unsent", nil)
		// The replayed Create makes the execution the start may have had; it
		// is retired, and the next process resumes.
		h.resumedOnce(w, id, before, 2, 1)
	})
	run("half-start-unsent/accepted", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "half-start-unsent", func(h *harness) {
			peer := h.pair.View(Peer)
			key := fmt.Sprintf("pair-%s-%s-%d", h.pair.ID, Peer, peer.Generation)
			h.executions.mu.Lock()
			defer h.executions.mu.Unlock()
			accepted := fmt.Sprintf("exec-%d", len(h.executions.order)+1)
			h.executions.processes[accepted] = &fakeProcess{record: execution.Record{ID: accepted, OwnerID: h.pair.OwnerID, SessionID: h.pair.SessionID,
				IdempotencyKey: key, Argv: peer.StartArgv, Agent: &execution.AgentAnnotation{Launcher: execution.PairLauncher, Kind: "codex"},
				LiveInput: true, PeerKey: peer.ProcessKey, Status: execution.StateRunning}}
			h.executions.order = append(h.executions.order, accepted)
		})
		h.resumedOnce(w, id, before, 1, 1)
		if p := h.executions.process(lastOf(before)); !p.ended {
			t.Fatalf("the accepted execution %s still runs", lastOf(before))
		}
	})
	// The next process runs, its handshake unanswered: the deployed release
	// cannot continue a handshake, retires it and resumes in a new one.
	run("half-start-handshake", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "half-start-handshake", nil)
		h.resumedOnce(w, id, before, 1, 1)
	})
	// A start the newer release saved waiting. The deployed
	// release takes it for a start of unknown outcome: it replays the
	// Create until the sandbox takes it, keeps the message meanwhile, and
	// the execution the replay made is retired before the next one resumes.
	for _, c := range []struct {
		name    string
		refusal error
	}{{"wait-sandbox", execution.ErrCapacity}, {"wait-unresolved", errors.New("output budget: lock timeout")}} {
		run(c.name, func(t *testing.T) {
			skipOwnWait(t)
			h, id, before, w := handedPeer(t, c.name, func(h *harness) { h.executions.createRefusal = c.refusal })
			h.waitsUntilAdmitted(id, before)
			h.resumedOnce(w, id, before, 2, 1)
		})
	}
	run("wait-first", func(t *testing.T) {
		skipOwnWait(t)
		h, id, before, w := handedPeer(t, "wait-first", func(h *harness) { h.executions.createRefusal = execution.ErrCapacity })
		h.waitsUntilAdmitted(id, before)
		h.startedOnce(w, id, before, 2)
	})
	// The retry of a failed handshake that waited: no thread opened before
	// the failure, so the next process opens one and counts no other
	// restart. A release that knows the retry is ready with its
	// reason; before it the Manager restart's reason replaces it.
	run("wait-after-retry", func(t *testing.T) {
		skipOwnWait(t)
		h, id, before, w := handedPeer(t, "wait-after-retry", func(h *harness) { h.executions.createRefusal = execution.ErrCapacity })
		reason, handed := h.pair.View(Peer).StateReason, h.pair.EventSeq
		h.waitsUntilAdmitted(id, before)
		h.startedOnce(w, id, before, 2)
		want := map[bool]string{true: reason, false: "manager_restart"}[knowsRetry]
		var ready []Event
		for _, e := range h.eventsOf(EventAgentStatus) {
			if e.Role == Peer && e.Seq > handed && e.Data["state"] == "ready" {
				ready = append(ready, e)
			}
		}
		if peer := h.stored().View(Peer); len(peer.Restarts) != 1 || len(ready) == 0 || ready[0].Data["reason"] != want {
			t.Fatalf("restarts %v, ready %v (want reason %s)", peer.Restarts, ready, want)
		}
	})
	// The named degradation, after the replay: the execution the replay
	// made is retired and holds resources; once they drain the deployed
	// release starts the next process, and a refusal of that start fails it
	// as before (the newer release waits): unavailable, the message dropped
	// with a notice to its sender.
	run("wait-sandbox/replayed-held-refused", func(t *testing.T) {
		skipOwnWait(t)
		h, id, before, w := handedPeer(t, "wait-sandbox", func(h *harness) {
			h.executions.createRefusal, h.executions.retainResources, h.executions.holdResources = execution.ErrCapacity, true, true
		})
		h.waitsUntilAdmitted(id, before)
		h.eventually("replayed and retired", func() bool { return len(h.stored().View(Peer).Retiring) == 1 })
		replayed := h.stored().View(Peer).Retiring[0]
		h.executions.mu.Lock()
		h.executions.createRefusal, h.executions.holdResources = execution.ErrCapacity, false
		h.executions.mu.Unlock()
		h.executions.drain(replayed)
		time.Sleep(2 * housekeepingPeriod)
		synctest.Wait()
		h.eventually("peer unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
		h.eventually("message dropped", func() bool { return h.droppedMessage(id) })
		synctest.Wait()
		if peer := h.stored().View(Peer); peer.StateReason != "start_failed" || h.providerWrites(id) != 0 || h.noticeOf("unavailable (start failed)") != 1 {
			t.Fatalf("peer %s/%s, written %d, notices %d", peer.State, peer.StateReason, h.providerWrites(id), h.noticeOf("unavailable (start failed)"))
		}
		if all, running := h.peerProcesses(); len(running) != 0 || len(all) != len(before)+1 {
			t.Fatalf("processes %v running %v (before %v)", all, running, before)
		}
		w.check(t, 1)
	})
	// The named degradation: once the sandbox's processes are known stopped
	// the deployed release starts the next process, and a refusal of that
	// start fails it as before: unavailable, the message dropped with a
	// notice to its sender.
	run("wait-sandbox/processes-stopped", func(t *testing.T) {
		skipOwnWait(t)
		h, id, before, w := handedPeer(t, "wait-sandbox", func(h *harness) {
			h.executions.createRefusal = execution.ErrCapacity
			h.sandboxes.status = session.StateDeleted
		})
		h.eventually("peer unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
		h.eventually("message dropped", func() bool { return h.droppedMessage(id) })
		synctest.Wait()
		if peer := h.stored().View(Peer); peer.StateReason != "start_failed" || h.providerWrites(id) != 0 || h.noticeOf("unavailable (start failed)") != 1 {
			t.Fatalf("peer %s/%s, written %d, notices %d", peer.State, peer.StateReason, h.providerWrites(id), h.noticeOf("unavailable (start failed)"))
		}
		if all, _ := h.peerProcesses(); !slices.Equal(all, before) {
			t.Fatalf("processes %v (before %v)", all, before)
		}
		w.check(t, 0)
	})
	// A Stop during the wait stays stopping until the replay resolved the
	// start, then stops with nothing running or held.
	run("wait-sandbox/stop", func(t *testing.T) {
		skipOwnWait(t)
		h, _, _, _ := handedPeer(t, "wait-sandbox", func(h *harness) { h.executions.createRefusal = execution.ErrCapacity })
		if _, err := h.service.Stop(context.Background(), h.pair.OwnerID, h.pair.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * housekeepingPeriod)
		synctest.Wait()
		if h.snapshot().Status == StatusStopped {
			t.Fatal("stopped before the start of unknown outcome was resolved")
		}
		h.refuseCreates(nil)
		time.Sleep(2 * housekeepingPeriod)
		synctest.Wait()
		h.eventually("stopped", func() bool { return h.snapshot().Status == StatusStopped })
		all, running := h.peerProcesses()
		if len(running) != 0 || len(h.stored().View(Peer).Retiring) != 0 {
			t.Fatalf("after the stop: %v running %v, retiring %v", all, running, h.stored().View(Peer).Retiring)
		}
		for _, pid := range all {
			if state := h.executions.process(pid).record.ResourceState; state != "drained" {
				t.Fatalf("stopped while %s holds resources (%s)", pid, state)
			}
		}
	})
	// What the deployed release saves of a waiting start, for the newer
	// release to start on (return_test.go): the wait is gone.
	run("old-saved-wait", func(t *testing.T) {
		skipOwnWait(t)
		h, _, _, _ := handedPeer(t, "wait-sandbox", func(h *harness) { h.executions.createRefusal = execution.ErrCapacity })
		time.Sleep(housekeepingPeriod)
		synctest.Wait()
		h.onRunner(func(r *runner) { r.dirty = true; _ = r.save() }) // the deployed release saves the conversation
		if h.stored().Revision <= h.pair.Revision || len(h.stored().View(Peer).StartArgv) == 0 {
			t.Fatalf("revision %d after recovery, %d handed over; start %v", h.stored().Revision, h.pair.Revision, h.stored().View(Peer).StartArgv)
		}
		h.saveHandoff(handoffDir(t), "old-saved-wait")
	})
	// A start the runtime refused
	// for want of room waits in the newer release. The deployed release
	// starts it again at once, or replays the next generation's Create it
	// finds saved: once the runtime has room the peer resumes thread-1 once,
	// with no restart counted, and what it may have had is retired first.
	for _, c := range []struct {
		name  string
		added int
	}{
		{"room-retiring", 1},
		{"room-reaped", 1},
		// The replay makes the execution the start may have had: retired.
		{"room-next-unsent", 2},
		// The accepted execution is found and retired.
		{"room-next-accepted", 1},
		{"room-next-rejected-unknown", 1},
		// The execution whose dispatch answer was lost is retired.
		{"room-dispatch", 1},
	} {
		run(c.name, func(t *testing.T) {
			h, id, before, w := handedPeer(t, c.name, nil)
			// The runner's clock is the harness's (h.clock), not synctest's: a
			// start that waits for room (retryAt, from boundary 8 on) is due
			// only once h.clock passes it, so it moves with the sleep.
			h.clock.Add(2 * housekeepingPeriod)
			time.Sleep(2 * housekeepingPeriod)
			synctest.Wait()
			h.resumedOnce(w, id, before, c.added, 1)
			for _, pid := range before {
				if !h.executions.process(pid).ended {
					t.Fatalf("%s of the newer release still runs", pid)
				}
			}
		})
	}
	// The named degradation: while the runtime is still full the deployed
	// release's next start fails as before: unavailable, the message
	// dropped with one notice to its sender.
	run("room-reaped/still-full", func(t *testing.T) {
		h, id, before, w := handedPeer(t, "room-reaped", func(h *harness) { h.executions.createEnded = true })
		h.eventually("peer unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
		h.eventually("message dropped", func() bool { return h.droppedMessage(id) })
		synctest.Wait()
		if peer := h.stored().View(Peer); peer.StateReason != "start_failed" || h.providerWrites(id) != 0 || h.noticeOf("unavailable (start failed)") != 1 {
			t.Fatalf("peer %s/%s, written %d, notices %d", peer.State, peer.StateReason, h.providerWrites(id), h.noticeOf("unavailable (start failed)"))
		}
		if all, running := h.peerProcesses(); len(running) != 0 || len(all) != len(before)+1 {
			t.Fatalf("processes %v running %v (before %v)", all, running, before)
		}
		w.check(t, 1)
	})
	run("room-retiring/stop", func(t *testing.T) {
		h, _, _, _ := handedPeer(t, "room-retiring", func(h *harness) { h.executions.createEnded = true })
		h.stopsAfterDrain(nil)
	})
	// The named degradation: a stop saved without its Ending
	// while the start waits for the runtime. The deployed release (like it
	// does for a Codex start in its handshake) does not read that
	// execution's end, so it may stay stopping (the sandbox stays the
	// conversation's); it starts nothing and writes nothing. It saved the
	// stop's Ending, so its next Manager restart finishes the stop; the
	// newer release does too (return_test.go).
	run("room-dispatch-stopping", func(t *testing.T) {
		h, _, before, w := handedPeer(t, "room-dispatch-stopping", nil)
		pending := h.pair.View(Peer).ExecutionID
		time.Sleep(3 * housekeepingPeriod)
		synctest.Wait()
		if all, _ := h.peerProcesses(); !slices.Equal(all, before) || len(h.executions.process(pending).inputs) != 0 {
			t.Fatalf("processes %v (before %v), inputs to %s %d", all, before, pending, len(h.executions.process(pending).inputs))
		}
		w.check(t, 0)
		t.Logf("the deployed release: %s", h.snapshot().Status)
		h.saveHandoff(handoffDir(t), "old-saved-stopping")
		if peer := h.stored().View(Peer); peer.Ending == nil {
			t.Logf("no Ending saved: %+v", peer)
		}
		h.restart()
		synctest.Wait()
		time.Sleep(3 * housekeepingPeriod)
		synctest.Wait()
		h.eventually("stopped after a restart", func() bool { return h.stored().Status == StatusStopped })
		if all, running := h.peerProcesses(); !slices.Equal(all, before) || len(running) != 0 || len(h.executions.process(pending).inputs) != 0 {
			t.Fatalf("after the restart: processes %v running %v (before %v), inputs %d", all, running, before, len(h.executions.process(pending).inputs))
		}
		if peer := h.stored().View(Peer); len(peer.Retiring) != 0 || !resourcesGone(h.executions.process(pending).record.ResourceState) {
			t.Fatalf("stopped with %v retired, %s holding %q", peer.Retiring, pending, h.executions.process(pending).record.ResourceState)
		}
	})
	// What the store holds of an execution the newer release stored once
	// the deployed release loaded and saved the state again: the handoff
	// models the store's $set (setDocument), which keeps the fields that
	// release does not know (the store's own test:
	// TestRuntimeCapacityRejectionCodeSurvivesMongo). For return_test.go.
	run("old-saved-room", func(t *testing.T) {
		h := loadHandoff(t, handoffDir(t), "room-next-rejected-unknown")
		h.saveHandoff(handoffDir(t), "old-saved-room")
	})
	// What the deployed release saves of a pending retry, for the newer
	// release to start on (return_test.go): before boundary 6 the marker and
	// phase are gone.
	run("old-saved-restart", func(t *testing.T) {
		h, _, _, _ := handedPeer(t, "retry-running", func(h *harness) { h.executions.slowCancels = true })
		// The deployed release saved the conversation itself (its stream
		// attached), not only read it.
		if h.stored().Revision <= h.pair.Revision {
			t.Fatalf("revision %d after recovery, %d handed over", h.stored().Revision, h.pair.Revision)
		}
		ending := h.stored().View(Peer).Ending
		if ending == nil || ending.Action != endRestart || ending.Reason != "handshake_timeout" {
			t.Fatalf("ending %+v", ending)
		}
		h.saveHandoff(handoffDir(t), "old-saved-restart")
		if err := os.WriteFile(handoffDir(t)+"/old-knows-retry", []byte(fmt.Sprint(knowsRetry)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(handoffDir(t)+"/old-knows-wait", []byte(fmt.Sprint(knowsWait)), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	// The deployed release runs a conversation the newer one
	// saved with turn data, one more turn, and saves it again (for
	// return_test.go). Only primitives both releases have are used here.
	for _, kind := range []string{"claude", "codex"} {
		run("turn-data-"+kind, func(t *testing.T) {
			h := loadHandoff(t, handoffDir(t), "turn-data-"+kind)
			h.startHandoff()
			synctest.Wait()
			ended := func() int {
				n := 0
				for _, e := range h.eventsOf(EventAgentTurn) {
					if e.Data["phase"] == "completed" {
						n++
					}
				}
				return n
			}
			before := ended()
			if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: "downgrade-import-turn", To: Primary, Text: "on the deployed release"}); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn completed", func() bool { return ended() == before+1 })
			synctest.Wait()
			if h.stored().Revision <= h.pair.Revision {
				t.Fatalf("revision %d after the turn, %d handed over", h.stored().Revision, h.pair.Revision)
			}
			h.saveHandoff(handoffDir(t), "old-saved-turn-data-"+kind)
			if err := os.WriteFile(handoffDir(t)+"/old-knows-turn-data", []byte(fmt.Sprint(knowsTurnData)), 0o644); err != nil {
				t.Fatal(err)
			}
		})
	}
	// The Codex turn the newer release saved open (with what it
	// advanced so far) ends on the deployed release, which saves it again.
	run("turn-data-codex-open", func(t *testing.T) {
		h := loadHandoff(t, handoffDir(t), "turn-data-codex-open")
		h.startHandoff()
		synctest.Wait()
		ended := func() int {
			n := 0
			for _, e := range h.eventsOf(EventAgentTurn) {
				if e.Data["phase"] == "completed" {
					n++
				}
			}
			return n
		}
		before := ended()
		h.executions.mu.Lock()
		for _, id := range h.executions.order {
			if p := h.executions.processes[id]; !p.ended && p.turn != "" {
				h.executions.completeTurnLocked(p)
			}
		}
		h.executions.broadcastLocked()
		h.executions.mu.Unlock()
		h.eventually("open turn completed", func() bool { return ended() == before+1 })
		synctest.Wait()
		if h.stored().Revision <= h.pair.Revision {
			t.Fatalf("revision %d after the turn, %d handed over", h.stored().Revision, h.pair.Revision)
		}
		h.saveHandoff(handoffDir(t), "old-saved-turn-data-codex-open")
	})
	// This release reads
	// the accepted message with attachments the newer one stored and writes
	// its stored text, the block of paths included, once. Only primitives
	// both releases have are used here.
	run("attachments-accepted", func(t *testing.T) {
		h := loadHandoff(t, handoffDir(t), "attachments-accepted")
		inbox := h.pair.Inbox
		if len(inbox) != 1 {
			t.Fatalf("inbox %+v", inbox)
		}
		id, execution := inbox[0].ID, h.pair.View(Primary).ExecutionID
		h.startHandoff()
		synctest.Wait()
		h.attached(Primary)
		h.tick(blockedProbeMax)
		h.eventually("delivered", func() bool { return h.message(id).State == MessageDelivered })
		text := "look\n\n[Attached files — read them to see the content]\n- /workspace/attachments/a.txt\n- /workspace/attachments/b b.png\n"
		encoded, _ := json.Marshal(text)
		h.executions.mu.Lock()
		inputs := h.executions.processes[execution].inputs
		h.executions.mu.Unlock()
		written := 0
		for _, input := range inputs {
			if bytes.Contains(input, []byte("[Attached files")) {
				written++
				if !bytes.Contains(input, encoded) || bytes.Count(input, []byte("[Attached files")) != 1 {
					t.Fatalf("written %s, not the text %s", input, encoded)
				}
			}
		}
		if m := h.message(id); written != 1 || m.Text != text {
			t.Fatalf("%d writes with the block; message %+v", written, m)
		}
	})
	// This release reads
	// what the newer one stored after it canceled a Claude turn (fields and
	// an answer outcome this release does not know), answers the cancel's
	// key with the same finished operation without writing anything, and
	// runs the next message in a new turn of the same process. Only
	// primitives both releases have are used here.
	run("claude-cancel-completed", func(t *testing.T) {
		h := loadHandoff(t, handoffDir(t), "claude-cancel-completed")
		execution := h.pair.View(Primary).ExecutionID
		var command OperationCommand
		h.repo.mu.Lock()
		for _, c := range h.repo.commands {
			command = c
		}
		operations := len(h.repo.operationOutcomes)
		h.repo.mu.Unlock()
		h.executions.mu.Lock()
		written := len(h.executions.processes[execution].inputs)
		h.executions.mu.Unlock()
		if operations != 1 || command.IdempotencyKey != "c1" {
			t.Fatalf("%d operations handed over, command %+v", operations, command)
		}
		h.startHandoff()
		synctest.Wait()
		h.attached(Primary)
		again, err := h.service.RequestOperation(context.Background(), OperationRequestInput{OwnerID: "owner", ConversationID: h.pair.ID, Role: command.Role,
			Kind: command.Kind, IdempotencyKey: command.IdempotencyKey, ExpectedTurnID: command.ExpectedTurnID})
		if err != nil || again.ID != command.OperationID || again.State != OperationCompleted || again.Answer == nil || again.Answer.Outcome != "stopped" ||
			again.TargetEnd == nil || again.TargetEnd.Status != "interrupted" {
			t.Fatalf("the cancel's key on this release: %+v %v", again, err)
		}
		ended := func() int {
			n := 0
			for _, e := range h.eventsOf(EventAgentTurn) {
				if e.Data["phase"] == "completed" {
					n++
				}
			}
			return n
		}
		before := ended()
		m, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: "downgrade-import-turn", To: Primary, Text: "on the deployed release"})
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("turn completed", func() bool { return ended() == before+1 && h.message(m.ID).State == MessageDelivered })
		synctest.Wait()
		h.executions.mu.Lock()
		p := h.executions.processes[execution]
		inputs, over := len(p.inputs), p.ended
		h.executions.mu.Unlock()
		if a := h.stored().View(Primary); inputs != written+1 || over || h.executionOf(Primary) != execution || a.State != AgentReady || h.stored().Status != StatusActive || h.stored().Revision <= h.pair.Revision {
			t.Fatalf("after the turn: %d writes (were %d), process ended %v, participant %+v", inputs, written, over, a)
		}
	})
	// Even a release without the messenger must deliver the accepted
	// message to the primary once, with its stored label, and keep the
	// conversation active.
	run("sandbox-message-accepted", func(t *testing.T) {
		h := loadHandoff(t, handoffDir(t), "sandbox-message-accepted")
		inbox := h.pair.Inbox
		if len(inbox) != 1 {
			t.Fatalf("inbox %+v", inbox)
		}
		id, execution := inbox[0].ID, h.pair.View(Primary).ExecutionID
		h.startHandoff()
		synctest.Wait()
		h.attached(Primary)
		h.tick(blockedProbeMax)
		h.eventually("delivered", func() bool { return h.message(id).State == MessageDelivered })
		text := "Message from Claude in sandbox io:\nping"
		encoded, _ := json.Marshal(text)
		h.executions.mu.Lock()
		p := h.executions.processes[execution]
		inputs, over := p.inputs, p.ended
		h.executions.mu.Unlock()
		written := 0
		for _, input := range inputs {
			if bytes.Contains(input, []byte("ping")) {
				written++
				if !bytes.Contains(input, encoded) {
					t.Fatalf("written %s, not the text %s", input, encoded)
				}
			}
		}
		if m := h.message(id); written != 1 || m.Text != text || over || h.executionOf(Primary) != execution || h.stored().Status != StatusActive || h.stored().Revision <= h.pair.Revision {
			t.Fatalf("%d writes with the text; message %+v; process ended %v; status %s", written, m, over, h.stored().Status)
		}
		// The primary still has the messenger tools. Older releases ignore
		// both requests. No release may route either request to the partner
		// or prevent the owner's next message from running.
		h.executions.mu.Lock()
		answers := len(p.replies)
		h.executions.mu.Unlock()
		deadline, _ := json.Marshal(h.clock.Now().Add(30 * time.Second))
		h.executions.push(execution, "peer", `{"type":"sandbox.send","peer_request_id":"after-rollback-1","deadline_at":`+string(deadline)+`,"sandbox":"io","text":"must not be taken"}`)
		h.executions.push(execution, "peer", `{"type":"sandbox.list","peer_request_id":"after-rollback-2","deadline_at":`+string(deadline)+`}`)
		next, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: "downgrade-import-turn", To: Primary, Text: "on the deployed release"})
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("owner's turn completed", func() bool {
			m := h.message(next.ID)
			return m.State == MessageDelivered && m.TurnID != nil && h.eventSeq(turnCompleted(*m.TurnID)) != 0
		})
		synctest.Wait()
		h.executions.mu.Lock()
		taken := 0
		for _, other := range h.executions.processes {
			for _, input := range other.inputs {
				if bytes.Contains(input, []byte("must not be taken")) {
					taken++
				}
			}
		}
		h.executions.mu.Unlock()
		checkMessengerReplies(t, h.executions.process(execution), answers)
		if stored := h.stored(); taken != 0 || len(stored.Inbox) != 0 || stored.Status != StatusActive {
			t.Fatalf("the messenger's requests on this release: %d writes, inbox %+v, status %s", taken, stored.Inbox, stored.Status)
		}
	})
}
