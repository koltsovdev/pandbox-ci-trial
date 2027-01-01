package conversation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// codexPeerPair creates a pair whose Claude primary runs and whose Codex
// peer waits for its first message; fault then applies to the peer's
// starts.
func codexPeerPair(t *testing.T, fault func(f *fakeExecutions)) *harness {
	t.Helper()
	return startCodexPeerPair(newBareHarness(t), fault)
}

func startCodexPeerPair(h *harness, fault func(f *fakeExecutions)) *harness {
	h.t.Helper()
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		h.t.Fatal(err)
	}
	h.pair = p
	h.eventually("active", func() bool { return h.snapshot().Status == StatusActive })
	h.onRunner(func(r *runner) { r.startAgent(Primary, false, AgentStarting, "started_for_input") })
	h.eventually("primary ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { fault(f) })
	return h
}

// partnerMessage sends text from the primary to the peer and returns the
// accepted message's ID.
func (h *harness) partnerMessage(request, text string) string {
	h.t.Helper()
	primary := h.executionOf(Primary)
	before := len(h.executions.process(primary).replies)
	h.executions.sendToPeer(primary, request, text)
	h.eventually("decided", func() bool { return len(h.executions.process(primary).replies) > before })
	decision := h.executions.process(primary).replies[before]
	if !decision.OK {
		h.t.Fatalf("partner message refused: %+v", decision)
	}
	return decision.MessageID
}

// codexExecutions are the peer's executions, in order.
func (h *harness) codexExecutions() []string {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	var ids []string
	for _, id := range h.executions.order {
		if h.executions.processes[id].record.Agent.Kind == "codex" {
			ids = append(ids, id)
		}
	}
	return ids
}

// statuses are the agent.status events of role with that state.
func (h *harness) statuses(role Role, state string) []Event {
	var found []Event
	for _, e := range h.eventsOf(EventAgentStatus) {
		if e.Role == role && e.Data["state"] == state {
			found = append(found, e)
		}
	}
	return found
}

// peerInbox is the state of every message in the peer's inbox.
func (h *harness) peerInbox() []string {
	var states []string
	for _, item := range h.snapshot().Snapshot().Participants[Peer.index()].Inbox {
		states = append(states, item.State)
	}
	return states
}

func (h *harness) idleCodexPeerWithHistory() {
	h.t.Helper()
	h.partnerMessage("r0", "first")
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	h.idleBoth(61 * time.Minute)
	h.onRunner(func(r *runner) { r.startAgent(Primary, true, AgentStarting, "resumed_for_input") })
	h.eventually("primary ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
}

// A Codex handshake request without an answer
// restarts the peer within the restart budget, with the failure's reason and
// phase, keeping the partner's message; the fourth failure in a row makes it
// unavailable, drops the message and tells the sender. A thread that opened
// before is resumed by every retry, never replaced.
func TestCodexHandshakeTimeoutRestartsWithinTheBudget(t *testing.T) {
	for _, c := range []struct{ method, phase string }{
		{"initialize", "initialize"}, {"thread/start", "thread_start"}, {"thread/resume", "thread_resume"},
	} {
		t.Run(c.method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := codexPeerPair(t, func(*fakeExecutions) {})
				logs := &lockedBuffer{}
				h.useLogger(logs)
				opened := 0
				if c.method == "thread/resume" {
					h.idleCodexPeerWithHistory()
					opened = 1
				}
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{c.method: true} })
				id := h.partnerMessage("r1", "for the peer")
				for failure := 1; failure <= restartBudget+1; failure++ {
					synctest.Wait()
					if n := len(h.codexExecutions()); n != opened+failure {
						t.Fatalf("before failure %d: %d peer processes\n%s", failure, n, h.describeEvents())
					}
					if inbox := h.peerInbox(); !slices.Equal(inbox, []string{MessageAccepted}) {
						t.Fatalf("before failure %d the inbox is %v", failure, inbox)
					}
					time.Sleep(codexHandshakeTimeout)
					synctest.Wait()
				}
				peer := h.snapshot().View(Peer)
				if peer.State != AgentUnavailable || peer.StateReason != "handshake_timeout" || peer.StatePhase != c.phase {
					t.Fatalf("peer = %s/%s/%s, want unavailable/handshake_timeout/%s", peer.State, peer.StateReason, peer.StatePhase, c.phase)
				}
				if shown := h.snapshot().Snapshot().Participants[Peer.index()]; shown.StatePhase != c.phase {
					t.Fatalf("snapshot state_phase %q", shown.StatePhase)
				}
				executions := h.codexExecutions()[opened:]
				warnings := 0
				for _, record := range logs.records(t) {
					if record["reason"] != "handshake_timeout" || record["state"] == "exited" {
						continue
					}
					if warnings >= len(executions) || record["level"] != "WARN" || record["phase"] != c.phase ||
						record["execution_id"] != executions[warnings] || record["generation"] != float64(opened+warnings+1) {
						t.Fatalf("handshake warning = %v", record)
					}
					warnings++
				}
				if warnings != len(executions) {
					t.Fatalf("%d handshake warnings for %v", warnings, executions)
				}
				restarting := h.statuses(Peer, string(AgentRestarting))
				exited := h.statuses(Peer, "exited") // an idle stop is no exit
				if len(restarting) != restartBudget || len(exited) != restartBudget+1 {
					t.Fatalf("%d restarting, %d exited events\n%s", len(restarting), len(exited), h.describeEvents())
				}
				for n, e := range restarting {
					if e.Data["reason"] != "handshake_timeout" || e.Data["phase"] != c.phase || e.Data["execution_id"] != executions[n] {
						t.Fatalf("restarting %d = %v", n, e.Data)
					}
				}
				for n, e := range exited {
					if e.Data["reason"] != "handshake_timeout" || e.Data["phase"] != c.phase || e.Data["execution_id"] != executions[n] || e.Data["generation"] != opened+n+1 {
						t.Fatalf("exited %d = %v", n, e.Data)
					}
				}
				dropped := h.eventsOf(EventMessageDropped)
				if len(dropped) != 1 || dropped[0].Data["message_id"] != id || dropped[0].Data["reason"] != "agent_unavailable" {
					t.Fatalf("dropped = %+v", dropped)
				}
				notices := noticesTo(claudeInputs(t, h.executions.process(h.executionOf(Primary))))
				if len(notices) != 1 || !strings.Contains(notices[0], "unavailable (handshake timeout)") {
					t.Fatalf("notices to the sender = %q", notices)
				}
				for _, execution := range executions {
					resumes := inputsWithMethod(t, h.executions.process(execution), "thread/resume")
					starts := inputsWithMethod(t, h.executions.process(execution), "thread/start")
					switch {
					case c.method == "thread/resume" && (len(resumes) != 1 || len(starts) != 0 || resumes[0]["params"].(map[string]any)["threadId"] != "thread-1"):
						t.Fatalf("%s did not resume thread-1: %v %v", execution, resumes, starts)
					case c.method != "thread/resume" && len(resumes) != 0:
						t.Fatalf("%s resumed a thread that never opened", execution)
					}
				}
			})
		})
	}
}

// A Codex thread whose history is longer than lineLimit resumes at once: the
// resume asks for the thread without its turns. With them, the answer was cut
// as line_too_long, and every retry timed out until the peer was unavailable
// (production, 2026-11-08).
func TestCodexResumeOfALongHistoryIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) { f.resumeTurns = lineLimit + 1<<20 })
		h.idleCodexPeerWithHistory()
		h.partnerMessage("r1", "after the idle stop")
		h.eventually("delivered after the resume", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 2 })
		executions := h.codexExecutions()
		if len(executions) != 2 || len(h.statuses(Peer, string(AgentRestarting))) != 0 {
			t.Fatalf("%d peer processes\n%s", len(executions), h.describeEvents())
		}
		start := inputsWithMethod(t, h.executions.process(executions[0]), "thread/start")
		resume := inputsWithMethod(t, h.executions.process(executions[1]), "thread/resume")
		if len(start) != 1 || start[0]["params"].(map[string]any)["excludeTurns"] != nil ||
			len(resume) != 1 || resume[0]["params"].(map[string]any)["excludeTurns"] != true {
			t.Fatalf("thread/start %v, thread/resume %v", start, resume)
		}
	})
}

func TestOversizedCodexHandshakeReplyFailsPromptly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ method, phase string }{{"thread/start", "thread_start"}, {"initialize", "initialize"}} {
		t.Run(c.method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := codexPeerPair(t, func(f *fakeExecutions) {
					f.silent, f.slowCancels = map[string]bool{c.method: true}, true
				})
				logs := &lockedBuffer{}
				h.useLogger(logs)
				message := h.partnerMessage("r1", "for the peer")
				synctest.Wait()
				first := h.executionOf(Peer)
				request := h.requestOf(first, c.method)
				start := time.Now()
				// thread/start crosses the bound in the chunk with its newline.
				// initialize crosses it with an unfinished result string.
				prefix := fmt.Sprintf(`{"id":%d,"result":{"text":"`, request)
				h.pushCodexRow(first, prefix+strings.Repeat("x", lineLimit-len(prefix)))
				if c.method == "thread/start" {
					h.executions.push(first, "stdout", "x\"}}\n")
				} else {
					h.executions.push(first, "stdout", "x")
				}
				synctest.Wait()
				const reason = "handshake_reply_too_large"
				restarting := h.statuses(Peer, "restarting")
				if time.Since(start) != 0 || len(restarting) != 1 || restarting[0].Data["reason"] != reason ||
					restarting[0].Data["phase"] != c.phase || restarting[0].ExecutionID != first || restarting[0].Generation != 1 {
					t.Fatalf("before the timeout: %v\n%s", restarting, h.describeEvents())
				}
				if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 1 || gaps[0].Data["reason"] != "line_too_long" {
					t.Fatalf("gaps = %v", gaps)
				}
				if c.method == "initialize" {
					// The saved ending retains the restart action understood by
					// releases that predate this failure reason.
					raw, err := bson.Marshal(h.storedParticipant(Peer).Ending)
					if err != nil {
						t.Fatal(err)
					}
					var deployed deployedEnding
					if err := bson.Unmarshal(raw, &deployed); err != nil || deployed.Action != endRestart || deployed.Reason != reason || deployed.ExecutionID != first {
						t.Fatalf("deployed release reads ending %+v (%v)", deployed, err)
					}
					h.executions.push(first, "stdout", "\"}}\n") // tail arrives while cancellation is pending
				}
				h.executions.push(first, "stderr", "app-server diagnostic\n")
				h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
				h.executions.end(first, 143)
				synctest.Wait()
				exits := h.statuses(Peer, "exited")
				if len(exits) != 1 || exits[0].Data["reason"] != reason || exits[0].Data["phase"] != c.phase ||
					exits[0].ExecutionID != first || exits[0].Data["exit_code"] != 143 || exits[0].Data["stderr_tail"] != "app-server diagnostic" || h.deliveredMessage(message) != 1 {
					t.Fatalf("exit or delivery: %v\n%s", exits, h.describeEvents())
				}
				var states []string
				for _, record := range logs.records(t) {
					if record["reason"] != reason {
						continue
					}
					states = append(states, record["state"].(string))
					if record["phase"] != c.phase || record["execution_id"] != first || record["generation"] != float64(1) ||
						record["stderr_tail"] != nil || (record["state"] == "exited" && record["exit_code"] != float64(143)) {
						t.Fatalf("handshake warning = %v", record)
					}
				}
				if !slices.Equal(states, []string{"restarting", "exited"}) || strings.Contains(logs.String(), "app-server diagnostic") {
					t.Fatalf("warnings = %s", logs.String())
				}
			})
		})
	}
}

func (h *harness) pushCodexRow(id, row string) {
	h.t.Helper()
	for len(row) > 0 {
		chunk := row[:min(len(row), fakeRuntimeOutputChunk)]
		h.executions.push(id, "stdout", chunk)
		row = row[len(chunk):]
	}
}

func TestUnrelatedOversizedCodexOutputKeepsHandshakePending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
		message := h.partnerMessage("r1", "for the peer")
		synctest.Wait()
		id := h.executionOf(Peer)
		request := h.requestOf(id, "initialize")
		padding := strings.Repeat("x", lineLimit+1)
		reply := fmt.Sprintf(`{"id":%d,"result":"`, request) + padding + `"}` + "\n"
		h.pushCodexRow(id, fmt.Sprintf(`{"method":"notice","params":{"id":%d,"result":"%s"}}`+"\n", request, padding))
		// With no newline yet, this notification is discarded. A reply-shaped
		// fragment starts the next chunks of the same lost row.
		h.pushCodexRow(id, `{"method":"notice","params":"`+padding)
		h.pushCodexRow(id, reply)
		h.executions.lose(id, 1)
		h.pushCodexRow(id, reply)
		synctest.Wait()
		if h.storedParticipant(Peer).Ending != nil || len(h.statuses(Peer, "restarting")) != 0 || len(h.eventsOf(EventAgentOutputGap)) != 5 {
			t.Fatalf("unrelated output ended the handshake:\n%s", h.describeEvents())
		}
		// The next row starts on a known boundary and can answer the request.
		h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"userAgent":"fake"}}`+"\n", request))
		synctest.Wait()
		if h.deliveredMessage(message) != 1 || !slices.Equal(h.codexExecutions(), []string{id}) {
			t.Fatalf("the actual reply did not finish the handshake:\n%s", h.describeEvents())
		}
	})
}

func TestShortDiscardedCodexTailCannotAnswerAHandshake(t *testing.T) {
	for _, method := range []string{"initialize", "thread/start"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := codexPeerPair(t, func(f *fakeExecutions) { f.silent = map[string]bool{method: true} })
				message := h.partnerMessage("r1", "for the peer")
				synctest.Wait()
				id := h.executionOf(Peer)
				request := h.requestOf(id, method)
				h.pushCodexRow(id, strings.Repeat("x", lineLimit+1))
				tail, reply := `"result":{"userAgent":"fake"}`, `"result":{"userAgent":"fake"}`
				if method == "thread/start" {
					tail, reply = `"error":{"message":"unrelated refusal"}`, `"result":{"thread":{"id":"thread-1"}}`
				}
				h.executions.push(id, "stdout", fmt.Sprintf("{\"id\":%d,%s}\n", request, tail))
				synctest.Wait()
				if h.storedParticipant(Peer).State != AgentStarting || h.messageState(message) != MessageAccepted ||
					(method == "initialize" && len(inputsWithMethod(t, h.executions.process(id), "thread/start")) != 0) {
					t.Fatalf("unrelated tail answered %s:\n%s", method, h.describeEvents())
				}
				h.executions.push(id, "stdout", fmt.Sprintf("{\"id\":%d,%s}\n", request, reply))
				synctest.Wait()
				if h.deliveredMessage(message) != 1 {
					t.Fatalf("the following reply did not finish the handshake:\n%s", h.describeEvents())
				}
			})
		})
	}
}

// At the size limit, the crossing frame can already hold the entire
// envelope even when the line delimiter arrives in the following frame.
func TestOversizedCodexHandshakeClassifiesTheCrossingFrame(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"late_id", "conflicting_method"} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate_newline=%t", kind, separate), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := codexPeerPair(t, func(f *fakeExecutions) {
						f.silent = map[string]bool{"initialize": true}
					})
					message := h.partnerMessage("r1", "for the peer")
					synctest.Wait()
					id := h.executionOf(Peer)
					request := h.requestOf(id, "initialize")
					prefix, suffix := `{"error":{"message":"`, fmt.Sprintf(`x"},"id":%d}`, request)
					if kind == "conflicting_method" {
						prefix = fmt.Sprintf(`{"id":%d,"result":{"long":"`, request)
						suffix = `x"},"method":"notice"}`
					}
					h.pushCodexRow(id, prefix+strings.Repeat("x", lineLimit-len(prefix)))
					if !separate {
						suffix += "\n"
					}
					h.executions.push(id, "stdout", suffix)
					synctest.Wait()
					restarts := h.statuses(Peer, "restarting")
					if kind == "late_id" {
						if len(restarts) != 1 || restarts[0].Data["reason"] != "handshake_reply_too_large" ||
							restarts[0].Data["phase"] != "initialize" {
							t.Fatalf("oversized reply did not fail the pending request:\n%s", h.describeEvents())
						}
						return
					}
					if separate {
						h.executions.push(id, "stdout", "\n")
					}
					h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"userAgent":"fake"}}`+"\n", request))
					synctest.Wait()
					if len(restarts) != 0 || h.deliveredMessage(message) != 1 || !slices.Equal(h.codexExecutions(), []string{id}) {
						t.Fatalf("conflicting method ended the handshake:\n%s", h.describeEvents())
					}
				})
			})
		}
	}
}

func TestOversizedCodexReplyRequiresExactEnvelope(t *testing.T) {
	for _, c := range []struct {
		row      string
		complete bool
		matched  bool
	}{
		{`{"id":17,"result":{"thread":`, false, true},
		{`{"id":017,"result":{"thread":`, false, false},
		{`{"id":17,"Result":{"thread":`, false, false},
		{`{"id":17,"result":{"thread":{}}}`, true, true},
		{`{"error":{"message":"denied"},"id":17}`, true, true},
		{`{"id":17,"Result":{"thread":{}}}`, true, false},
		{`{"id":17,"method":"notice","params":{"result":{}}}`, true, false},
		{`{"id":17,"result":{"method":"nested"},"id":18`, false, false},
		{`{"id":17,"result":{"method":"nested"}}` + "\v", true, false},
	} {
		id, ok := oversizedCodexReplyID([]byte(c.row), c.complete)
		if ok != c.matched || c.matched && id != 17 {
			t.Errorf("%q (complete=%v): matched=%v, ID=%d", c.row, c.complete, ok, id)
		}
	}
}

func TestOversizedCodexRowWithConflictingMembersKeepsHandshakePending(t *testing.T) {
	t.Parallel()
	for _, conflict := range []string{`"method":"notice"`, `"error":{}`} {
		t.Run(conflict, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := codexPeerPair(t, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
				message := h.partnerMessage("r1", "for the peer")
				synctest.Wait()
				id := h.executionOf(Peer)
				request := h.requestOf(id, "initialize")
				prefix := fmt.Sprintf(`{"id":%d,"result":{},%s,"long":"`, request, conflict)
				padded := prefix + strings.Repeat("x", lineLimit-len(prefix))
				for _, complete := range []bool{true, false} {
					h.pushCodexRow(id, padded)
					crossing := `x` + `"}`
					if complete {
						crossing += "\n"
					}
					h.executions.push(id, "stdout", crossing)
					synctest.Wait()
					if p := h.storedParticipant(Peer); p.State != AgentStarting || len(p.Restarts) != 0 {
						t.Fatalf("conflicting members answered the handshake, complete=%v:\n%s", complete, h.describeEvents())
					}
					if !complete {
						h.executions.push(id, "stdout", "\n")
					}
				}
				h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"userAgent":"fake"}}`+"\n", request))
				synctest.Wait()
				if h.deliveredMessage(message) != 1 {
					t.Fatalf("the genuine reply did not finish the handshake:\n%s", h.describeEvents())
				}
			})
		})
	}
}

// The next process starts only once the old one
// ended and its resources were released, not when its cancellation was
// accepted; a late handshake answer of the old process sends nothing; the
// confirmed end publishes what the old process printed on stderr; the
// waiting message is then delivered once.
func TestCodexHandshakeRetryWaitsForTheOldProcessAndItsResources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) {
			f.silent, f.slowCancels = map[string]bool{"initialize": true}, true
			f.retainResources, f.holdResources = true, true
		})
		id := h.partnerMessage("r1", "for the peer")
		synctest.Wait()
		old := h.executionOf(Peer)
		request := h.requestOf(old, "initialize")
		h.executions.push(old, "stderr", "codex: waiting for the keyring\n")
		time.Sleep(codexHandshakeTimeout)
		synctest.Wait()
		only := func(what string) {
			t.Helper()
			if executions := h.codexExecutions(); len(executions) != 1 {
				t.Fatalf("%s: a process started beside %s: %v", what, old, executions)
			}
			if inbox := h.peerInbox(); !slices.Equal(inbox, []string{MessageAccepted}) {
				t.Fatalf("%s: the inbox is %v", what, inbox)
			}
		}
		h.executions.mu.Lock()
		canceled := slices.Contains(h.executions.cancels, old)
		h.executions.mu.Unlock()
		if !canceled || h.ended(old) {
			t.Fatalf("canceled %v, ended %v: want an accepted cancellation of a running process", canceled, h.ended(old))
		}
		only("canceled")
		stored := h.storedParticipant(Peer)
		if ending := stored.Ending; ending == nil || ending.Action != endRestart || !ending.Retry || ending.Reason != "handshake_timeout" || ending.Phase != "initialize" ||
			ending.Request != request || ending.ExecutionID != old || ending.Generation != 1 {
			t.Fatalf("ending = %+v", stored.Ending)
		}
		if stored.State != AgentRestarting || stored.StateReason != "handshake_timeout" || stored.StatePhase != "initialize" || len(stored.Restarts) != 1 {
			t.Fatalf("stored peer %s/%s/%s, restarts %v", stored.State, stored.StateReason, stored.StatePhase, stored.Restarts)
		}
		// The old process answers late: nothing goes on.
		h.executions.push(old, "stdout", fmt.Sprintf(`{"id":%d,"result":{"userAgent":"fake"}}`+"\n", request))
		synctest.Wait()
		if inputs := h.executions.process(old).inputs; len(inputs) != 1 {
			t.Fatalf("the old process got %d writes after its late answer", len(inputs)-1)
		}
		only("late answer")
		h.executions.end(old, 143)
		synctest.Wait()
		exited := h.statuses(Peer, "exited")
		if len(exited) != 1 || exited[0].Data["reason"] != "handshake_timeout" || exited[0].Data["phase"] != "initialize" ||
			exited[0].Data["exit_code"] != 143 || exited[0].Data["stderr_tail"] != "codex: waiting for the keyring" || exited[0].Data["execution_id"] != old {
			t.Fatalf("exited = %+v", exited)
		}
		h.onRunner(func(r *runner) { r.housekeeping() })
		synctest.Wait()
		only("resources held")
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdResources, f.silent = false, nil })
		h.eventually("delivered", func() bool {
			h.onRunner(func(r *runner) { r.housekeeping() })
			return len(h.eventsOf(EventMessageDelivered)) == 1
		})
		next := h.executionOf(Peer)
		if next == old || h.inputsWith(next, "for the peer") != 1 || h.eventsOf(EventMessageDelivered)[0].Data["message_id"] != id {
			t.Fatalf("delivered %+v by %s (%d writes)", h.eventsOf(EventMessageDelivered), next, h.inputsWith(next, "for the peer"))
		}
		h.eventually("ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
		synctest.Wait()
		if delivered := h.eventsOf(EventMessageDelivered); len(delivered) != 1 {
			t.Fatalf("delivered %d times", len(delivered))
		}
	})
}

// One budget for failed handshakes and exits — a
// handshake timeout, an exit and two refused initializes in a row: the
// fourth failure is final, with its own reason and phase. A phase goes with
// the reason it belongs to.
func TestExitsAndFailedHandshakesShareTheRestartBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
		id := h.partnerMessage("r1", "for the peer")
		synctest.Wait()
		time.Sleep(codexHandshakeTimeout)
		synctest.Wait()
		if view := h.storedParticipant(Peer); view.StateReason != "handshake_timeout" || view.StatePhase != "initialize" || len(h.codexExecutions()) != 2 {
			t.Fatalf("after the timeout %s/%s, processes %v", view.StateReason, view.StatePhase, h.codexExecutions())
		}
		// The retry's process exits during its handshake; its restart waits
		// for what it left.
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
		h.executions.end(h.executionOf(Peer), 1)
		synctest.Wait()
		if view := h.storedParticipant(Peer); view.State != AgentRestarting || view.StateReason != "process_exited" || view.StatePhase != "" {
			t.Fatalf("after the exit %s/%s/%q", view.State, view.StateReason, view.StatePhase)
		}
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.silent, f.failInitialize, f.retainResources, f.holdResources = nil, true, false, false
		})
		h.eventually("released", func() bool {
			h.onRunner(func(r *runner) { r.housekeeping() })
			return h.snapshot().View(Peer).State == AgentUnavailable
		})
		peer := h.snapshot().View(Peer)
		if peer.State != AgentUnavailable || peer.StateReason != "initialize_failed" || peer.StatePhase != "initialize" || len(h.codexExecutions()) != 4 {
			t.Fatalf("peer = %s/%s/%s after %d processes\n%s", peer.State, peer.StateReason, peer.StatePhase, len(h.codexExecutions()), h.describeEvents())
		}
		var reasons []any
		for _, e := range h.statuses(Peer, string(AgentRestarting)) {
			reasons = append(reasons, e.Data["reason"])
		}
		if want := []any{"handshake_timeout", "process_exited", "initialize_failed"}; !slices.Equal(reasons, want) {
			t.Fatalf("restarts %v, want %v", reasons, want)
		}
		if dropped := h.eventsOf(EventMessageDropped); len(dropped) != 1 || dropped[0].Data["message_id"] != id {
			t.Fatalf("dropped = %+v", dropped)
		}
	})
}

// A Manager restart during a retry keeps its reason,
// its phase and the restarts it spent — while the old process still runs,
// once it ended with its resources still held, and during the next
// process's handshake (which costs no restart).
func TestManagerRestartKeepsAHandshakeRetryAndItsBudget(t *testing.T) {
	for _, window := range []string{"old process running", "old resources held", "next handshake"} {
		t.Run(window, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := codexPeerPair(t, func(f *fakeExecutions) {
					f.silent = map[string]bool{"thread/start": true}
					f.slowCancels = window == "old process running"
					f.retainResources, f.holdResources = window == "old resources held", window == "old resources held"
				})
				id := h.partnerMessage("r1", "for the peer")
				synctest.Wait()
				if window == "old process running" {
					h.executions.push(h.executionOf(Peer), "stderr", "before the Manager restart\n")
					// A stdout row advances the saved cursor past that stderr.
					h.executions.push(h.executionOf(Peer), "stdout", "\n")
					synctest.Wait()
				}
				time.Sleep(codexHandshakeTimeout)
				synctest.Wait()
				first, before := h.codexExecutions()[0], h.storedParticipant(Peer)
				inWindow := map[string]bool{
					"old process running": before.Ending != nil && before.Ending.retry() && !h.ended(first),
					"old resources held":  before.Ending == nil && before.ProcessEnded && slices.Equal(before.Retiring, []string{first}),
					"next handshake":      before.Ending == nil && len(h.codexExecutions()) == 2 && before.ExecutionID != first,
				}[window]
				if !inWindow {
					t.Fatalf("not in the window: %+v, processes %v", before, h.codexExecutions())
				}
				h.restart()
				synctest.Wait()
				switch window {
				case "old process running":
					h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = false })
					h.executions.push(first, "stderr", "after the Manager restart\n")
					h.executions.end(first, 143)
				case "old resources held":
					h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = false, false })
					h.eventually("released", func() bool {
						h.onRunner(func(r *runner) { r.housekeeping() })
						return len(h.codexExecutions()) == 2
					})
				}
				synctest.Wait()
				if window == "old process running" {
					exits := h.statuses(Peer, "exited")
					if len(exits) != 1 || exits[0].Data["stderr_tail"] != "after the Manager restart" {
						t.Fatalf("exit after Manager restart = %v", exits)
					}
				}
				stored := h.storedParticipant(Peer)
				if stored.State != AgentRestarting || stored.StateReason != "handshake_timeout" || stored.StatePhase != "thread_start" || len(stored.Restarts) != 1 {
					t.Fatalf("after the Manager restart: %s/%s/%s, restarts %v\n%s", stored.State, stored.StateReason, stored.StatePhase, stored.Restarts, h.describeEvents())
				}
				for range restartBudget {
					time.Sleep(codexHandshakeTimeout)
					synctest.Wait()
				}
				peer := h.snapshot().View(Peer)
				if peer.State != AgentUnavailable || peer.StateReason != "handshake_timeout" || len(h.storedParticipant(Peer).Restarts) != restartBudget {
					t.Fatalf("peer = %s/%s, restarts %v\n%s", peer.State, peer.StateReason, h.storedParticipant(Peer).Restarts, h.describeEvents())
				}
				if slices.ContainsFunc(h.eventsOf(EventAgentStatus), func(e Event) bool { return e.Data["reason"] == "manager_restart" }) {
					t.Fatalf("the retry was renamed manager_restart:\n%s", h.describeEvents())
				}
				if dropped := h.eventsOf(EventMessageDropped); len(dropped) != 1 || dropped[0].Data["message_id"] != id {
					t.Fatalf("dropped = %+v", dropped)
				}
			})
		})
	}
}

// The retry is one transition. While its save is
// not confirmed nothing is canceled and nothing starts; a Manager that dies
// then never counted it.
func TestUnsavedHandshakeFailureCountsNoRestart(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.failInitialize = true })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool { e := p.View(Peer).Ending; return e != nil && e.retry() }
	})
	h.partnerMessage("r1", "for the peer")
	h.eventually("failure applied", func() bool {
		failed := false
		h.onRunner(func(r *runner) { failed = r.conv.Participant(Peer).Ending != nil })
		return failed
	})
	time.Sleep(50 * time.Millisecond)
	first := h.codexExecutions()
	h.executions.mu.Lock()
	canceled := slices.Contains(h.executions.cancels, first[0])
	h.executions.mu.Unlock()
	if canceled || len(first) != 1 {
		t.Fatalf("before the save: canceled %v, processes %v", canceled, first)
	}
	h.service.Close() // the failed save stays failed until this Manager is gone
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	h.eventually("unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
	// The unsaved failure counted nothing: four more failures, not three.
	if executions := h.codexExecutions(); len(executions) != restartBudget+2 {
		t.Fatalf("%d processes: %v\n%s", len(executions), executions, h.describeEvents())
	}
}

// The handshake deadline of a process whose exit
// was applied (its restart waits for what it left) changes nothing: the
// exit's restart goes on and its message waits for it.
func TestHandshakeDeadlineOfAnEndedProcessChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) {
			f.silent = map[string]bool{"initialize": true}
			f.retainResources, f.holdResources = true, true
		})
		id := h.partnerMessage("r1", "for the peer")
		synctest.Wait()
		h.executions.end(h.executionOf(Peer), 1)
		synctest.Wait()
		time.Sleep(codexHandshakeTimeout)
		synctest.Wait()
		stored := h.storedParticipant(Peer)
		if stored.State != AgentRestarting || stored.StateReason != "process_exited" || stored.Ending != nil || len(stored.Restarts) != 1 ||
			len(h.eventsOf(EventMessageDropped)) != 0 || !slices.Equal(h.peerInbox(), []string{MessageAccepted}) {
			t.Fatalf("peer %s/%s, ending %+v, restarts %v, inbox %v\n%s", stored.State, stored.StateReason, stored.Ending, stored.Restarts, h.peerInbox(), h.describeEvents())
		}
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.holdResources, f.retainResources, f.silent = false, false, nil
		})
		h.eventually("delivered", func() bool {
			h.onRunner(func(r *runner) { r.housekeeping() })
			return len(h.eventsOf(EventMessageDelivered)) == 1 && h.eventsOf(EventMessageDelivered)[0].Data["message_id"] == id
		})
	})
}

// A stop while a retry waits — for the old
// process's end or for its resources — wins, also when the stop's save
// failed: nothing new starts.
func TestStopWinsOverAHandshakeRetry(t *testing.T) {
	for _, wait := range []string{"old process", "old resources"} {
		t.Run(wait, func(t *testing.T) {
			h := codexPeerPair(t, func(f *fakeExecutions) {
				f.failInitialize = true
				f.slowCancels = wait == "old process"
				f.retainResources, f.holdResources = wait == "old resources", wait == "old resources"
			})
			h.partnerMessage("r1", "for the peer")
			first := ""
			h.eventually("retry waits", func() bool {
				stored := h.storedParticipant(Peer)
				if executions := h.codexExecutions(); len(executions) == 1 {
					first = executions[0]
				}
				return stored.State == AgentRestarting && (stored.Ending != nil || len(stored.Retiring) == 1)
			})
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err == nil {
				t.Fatal("the stop intent could not be saved")
			}
			if wait == "old process" {
				// Slow cancellations: both processes end later.
				h.executions.end(first, 143)
				h.executions.end(h.executionOf(Primary), 143)
			}
			h.fault(func(m *memoryRepository, f *fakeExecutions) { m.failReplace, f.holdResources = nil, false })
			h.eventually("stopped", func() bool {
				if r := h.runner(); r != nil {
					// The runner ends with the stop.
					_ = r.call(context.Background(), func() error { r.housekeeping(); return nil })
				}
				return h.stored().Status == StatusStopped
			})
			if executions := h.codexExecutions(); len(executions) != 1 {
				t.Fatalf("a process started after the stop: %v", executions)
			}
			if wait == "old process" && h.exits(Peer) != 0 {
				t.Fatalf("stop overtook the handshake ending:\n%s", h.describeEvents())
			}
		})
	}
}

func TestFailedStartGuardHonorsAnUnsavedStop(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
	h.partnerMessage("r1", "for the peer")
	h.attached(Peer)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err == nil {
		t.Fatal("the stop intent unexpectedly saved")
	}
	var closing, before, unchanged bool
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		closing, before = r.closing(), a.Ending == nil && r.hasProcess(Peer)
		r.endCodexStart(Peer, startFailure{reason: "initialize_failed", phase: "initialize", request: 1})
		unchanged = a.Ending == nil && len(a.Restarts) == 0 && a.State == AgentStarting
	})
	if !closing || !before || !unchanged {
		t.Fatalf("stop precedence: closing=%v, running before the ending=%v, start preserved=%v", closing, before, unchanged)
	}
}

// Every change into restarting or unavailable is
// logged once saved, with its reason, phase, generation and execution, and
// never the message text.
func TestRestartingAndUnavailableAreLogged(t *testing.T) {
	logs := &lockedBuffer{}
	h := codexPeerPair(t, func(f *fakeExecutions) { f.failInitialize = true })
	h.useLogger(logs)
	h.partnerMessage("r1", "secret text for the peer")
	h.eventually("unavailable", func() bool { return h.snapshot().View(Peer).State == AgentUnavailable })
	executions := h.codexExecutions()
	records := logs.records(t)
	var states []string
	for _, record := range records {
		if record["msg"] != "conversation participant restarting" && record["msg"] != "conversation participant unavailable" {
			continue
		}
		n := len(states)
		states = append(states, record["state"].(string))
		if record["conversation_id"] != h.pair.ID || record["role"] != "peer" || record["kind"] != "codex" || record["reason"] != "initialize_failed" ||
			record["phase"] != "initialize" || record["generation"] != float64(n+1) || record["execution_id"] != executions[n] {
			t.Fatalf("log %d = %v", n, record)
		}
	}
	if want := []string{"restarting", "restarting", "restarting", "unavailable"}; !slices.Equal(states, want) {
		t.Fatalf("logged %v, want %v", states, want)
	}
	if strings.Contains(logs.String(), "secret text") {
		t.Fatal("a message text was logged")
	}
}

// A handshake write the runtime refused
// (handshake_failed) is retried like a timeout, with the phase of the
// request it followed: the initialized notification belongs to initialize.
func TestRefusedHandshakeWriteIsRetried(t *testing.T) {
	for _, c := range []struct{ method, phase string }{{"initialized", "initialize"}, {"thread/start", "thread_start"}} {
		t.Run(c.method, func(t *testing.T) {
			refused := 0
			h := codexPeerPair(t, func(f *fakeExecutions) {
				f.refuseWrite = func(data []byte) bool {
					if refused == 0 && strings.Contains(string(data), fmt.Sprintf(`"method":%q`, c.method)) {
						refused++
						return true
					}
					return false
				}
			})
			id := h.partnerMessage("r1", "for the peer")
			h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
			restarting := h.statuses(Peer, string(AgentRestarting))
			if len(restarting) != 1 || restarting[0].Data["reason"] != "handshake_failed" || restarting[0].Data["phase"] != c.phase ||
				h.eventsOf(EventMessageDelivered)[0].Data["message_id"] != id || len(h.codexExecutions()) != 2 {
				t.Fatalf("restarting %v, processes %v\n%s", restarting, h.codexExecutions(), h.describeEvents())
			}
			ending := h.statuses(Peer, "exited")
			first := h.codexExecutions()[0]
			if len(ending) != 1 || ending[0].Data["phase"] != c.phase || ending[0].Data["execution_id"] != first {
				t.Fatalf("exited = %v", ending)
			}
			// The turn the message started took the reason, and its phase: the
			// ready state after that turn has neither (the ready state before
			// it, until the turn starts, still names the restart).
			h.eventually("ready after the message's turn", func() bool {
				for _, e := range h.eventsOf(EventAgentTurn) {
					if e.Role == Peer && e.Data["phase"] == "completed" {
						return h.snapshot().View(Peer).State == AgentReady
					}
				}
				return false
			})
			if view := h.snapshot().View(Peer); view.StateReason != "" || view.StatePhase != "" {
				t.Fatalf("ready peer %s/%s", view.StateReason, view.StatePhase)
			}
		})
	}
}

// A handshake deadline while V1 already ends the
// process for another reason (its output became unreadable) changes
// nothing: that ending decides, as an exit, and the message waits.
func TestHandshakeDeadlineDuringAnotherEndingChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := codexPeerPair(t, func(f *fakeExecutions) { f.silent, f.slowCancels = map[string]bool{"initialize": true}, true })
		id := h.partnerMessage("r1", "for the peer")
		synctest.Wait()
		first := h.executionOf(Peer)
		// V1 cannot follow the running process (its reader failed for good).
		h.onRunner(func(r *runner) {
			r.readerFailed(Peer, 1, first, "runtime_identity_changed", execution.Record{ID: first, Status: execution.StateRunning}, nil, false)
		})
		if ending := h.storedParticipant(Peer).Ending; ending == nil || ending.Action != endRestart || ending.Retry {
			t.Fatalf("ending = %+v", ending)
		}
		time.Sleep(codexHandshakeTimeout)
		synctest.Wait()
		if ending := h.storedParticipant(Peer).Ending; ending == nil || ending.Action != endRestart || ending.Retry || len(h.storedParticipant(Peer).Restarts) != 0 {
			t.Fatalf("the deadline replaced the ending: %+v, restarts %v", ending, h.storedParticipant(Peer).Restarts)
		}
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent, f.slowCancels = nil, false })
		h.executions.end(first, 143)
		h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
		if h.eventsOf(EventMessageDelivered)[0].Data["message_id"] != id || slices.ContainsFunc(h.eventsOf(EventAgentStatus), func(e Event) bool {
			return e.Data["reason"] == "handshake_timeout"
		}) {
			t.Fatalf("events:\n%s", h.describeEvents())
		}
	})
}

// An older unavailable ending has no phase. The exit event omits it.
func TestEndingSavedWithoutAPhaseEndsWithoutOne(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	peer := h.executionOf(Peer)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Peer)
		a.Ending = &Ending{Generation: a.Generation, ExecutionID: peer, Action: endUnavailable, Reason: "handshake_timeout", At: r.now()}
		r.setAgentState(Peer, AgentUnavailable, "handshake_timeout")
	})
	h.executions.end(peer, 143)
	h.eventually("exited", func() bool { return len(h.statuses(Peer, "exited")) == 1 })
	exited := h.statuses(Peer, "exited")[0]
	if _, named := exited.Data["phase"]; named || exited.Data["reason"] != "handshake_timeout" || exited.Data["execution_id"] != peer {
		t.Fatalf("exited = %v", exited.Data)
	}
}

// deployedEnding is Ending as release f30e052f (boundary 4, deployed on
// 2026-11-06) stores it. A rollback to that release must find an action it
// knows in what this one saved.
type deployedEnding struct {
	Generation  int       `bson:"generation"`
	ExecutionID string    `bson:"execution_id"`
	Action      string    `bson:"action"`
	Reason      string    `bson:"reason"`
	At          time.Time `bson:"at"`
}

// TestHandshakeRetryIsARestartToTheDeployedRelease: the saved retry of a
// failed Codex start reads as a plain restart in the deployed release, and
// a plain restart that release saved is no retry here.
func TestHandshakeRetryIsARestartToTheDeployedRelease(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.failInitialize, f.slowCancels = true, true })
	h.partnerMessage("r1", "for the peer")
	h.eventually("retry saved", func() bool { e := h.storedParticipant(Peer).Ending; return e != nil })
	saved := *h.storedParticipant(Peer).Ending
	if !saved.retry() || saved.Reason != "initialize_failed" {
		t.Fatalf("saved ending = %+v", saved)
	}
	raw, err := bson.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var stored Ending
	if err := bson.Unmarshal(raw, &stored); err != nil || !stored.retry() || stored.Phase != saved.Phase || stored.Request != saved.Request {
		t.Fatalf("this release reads its own retry back as %+v (%v)", stored, err)
	}
	var deployed deployedEnding
	if err := bson.Unmarshal(raw, &deployed); err != nil {
		t.Fatal(err)
	}
	want := deployedEnding{Generation: saved.Generation, ExecutionID: saved.ExecutionID, Action: "restart", Reason: saved.Reason, At: saved.At}
	if !deployed.At.Equal(want.At) || deployed.Generation != want.Generation || deployed.ExecutionID != want.ExecutionID ||
		deployed.Action != want.Action || deployed.Reason != want.Reason {
		t.Fatalf("the deployed release reads %+v, want %+v", deployed, want)
	}

	raw, err = bson.Marshal(deployedEnding{Generation: 3, ExecutionID: "exec-3", Action: "restart", Reason: "handshake_timeout", At: saved.At})
	if err != nil {
		t.Fatal(err)
	}
	var back Ending
	if err := bson.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.retry() || back.Action != endRestart {
		t.Fatalf("a restart the deployed release saved reads %+v", back)
	}
}
