package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// idleEnding reports the idle stop of role's process: saved, or finished.
func (h *harness) idleEnding(role Role) bool {
	stored := h.storedParticipant(role)
	return (stored.Ending != nil && stored.Ending.Action == endIdle) || (stored.State == AgentIdle && stored.StateReason == "inactivity")
}

// claudeBackgroundRows splits the recorded Claude background task
// (testdata/protocol) into its rows up to the end of the turn that started
// it (the task runs on), up to its notification, and the turn the CLI then
// starts on its own.
func claudeBackgroundRows(t *testing.T) (running, notified, owed []protocolRow) {
	t.Helper()
	var rows []protocolRow
	for _, row := range loadProtocol(t, "claude-background-task") {
		if row.out() {
			rows = append(rows, row)
		}
	}
	split := slices.IndexFunc(rows, func(row protocolRow) bool { return row.fields["subtype"] == "task_started" })
	end := slices.IndexFunc(rows, func(row protocolRow) bool { return row.fields["subtype"] == "task_notification" })
	turnEnd := split + slices.IndexFunc(rows[split:], func(row protocolRow) bool { return row.fields["type"] == "result" })
	if split < 0 || turnEnd < split || end < turnEnd {
		t.Fatal("fixture lacks a background task that outlives its turn")
	}
	return rows[:turnEnd+1], rows[turnEnd+1 : end+1], rows[end+1:]
}

// Background work keeps the process from idling. A
// Claude task moved to the background holds the idle stop; once it ends,
// the turn the CLI owes for it does too, until that turn starts or
// claudeWakeupWait passes.
func TestClaudeBackgroundTaskAndItsOwedTurnHoldTheIdleStop(t *testing.T) {
	for _, owed := range []string{"turn starts", "no turn"} {
		t.Run(owed, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			execution := h.executionOf(Primary)
			running, notified, turn := claudeBackgroundRows(t)
			push := func(rows []protocolRow) {
				for _, row := range rows {
					h.executions.push(execution, "stdout", string(row.raw)+"\n")
				}
			}
			push(running)
			h.eventually("turn ended, task running", func() bool {
				return len(h.eventsOf(EventAgentBackground)) == 1 && h.snapshot().View(Primary).State == AgentReady
			})
			h.tick(time.Hour)
			if h.idleEnding(Primary) {
				t.Fatal("stopped with a background task running")
			}
			push(notified)
			h.eventually("task ended", func() bool {
				return len(h.eventsOf(EventAgentBackground)) == 2 && h.snapshot().View(Primary).State == AgentReady
			})
			// Make the idle timeout elapse while the owed turn is still in
			// its own shorter wake-up window.
			h.onRunner(func(r *runner) { r.conv.ActivityAt = h.clock.Now().Add(-idleTimeout) })
			h.tick(time.Second)
			if h.idleEnding(Primary) {
				t.Fatal("stopped before the turn its finished task owes")
			}
			if owed == "turn starts" {
				push(turn)
				h.eventually("owed turn completed", func() bool {
					turns := h.eventsOf(EventAgentTurn)
					return len(turns) > 0 && turns[len(turns)-1].Data["phase"] == "completed" && turns[len(turns)-1].Data["kind"] == turnBackground
				})
				h.tick(idleTimeout)
			} else {
				h.tick(claudeWakeupWait - 2*time.Second)
				if h.idleEnding(Primary) {
					t.Fatal("stopped inside the wait for the owed turn")
				}
				h.tick(time.Second)
			}
			if !h.idleEnding(Primary) {
				t.Fatalf("not stopped once quiet: %+v", h.snapshot().View(Primary))
			}
		})
	}
}

// Output of a Claude process that was
// lost may have held the start of a background task, and nothing the
// process prints later proves what the gap hid (a task list names no turn
// the gap started, nor a task that ended inside it and owes a turn). The
// gapped process is not quiet until it ends, after the idle timeout,
// after a Manager restart, and once a task list shows none.
func TestClaudeOutputLostBesideABackgroundTaskHoldsTheIdleStop(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("manager restart %v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			execution := h.executionOf(Primary)
			running, notified, owed := claudeBackgroundRows(t)
			for _, row := range running {
				if row.fields["subtype"] == "task_started" {
					h.executions.lose(execution, 1)
					continue
				}
				h.executions.push(execution, "stdout", string(row.raw)+"\n")
			}
			h.eventually("turn ended after the gap", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.Gapped && stored.State == AgentReady && stored.TurnID == ""
			})
			view := h.snapshot().Snapshot().Participants[0]
			if len(view.BackgroundTasks) != 0 || !view.BackgroundTasksIncomplete || !slices.Contains(view.Busy, BusyBackground) {
				t.Fatalf("lost task start not shown as unknown background work: %+v", view)
			}
			if restart {
				h.restart()
				h.eventually("reattached", func() bool { return h.snapshot().View(Primary).Stream != nil })
			}
			h.tick(time.Hour)
			if h.idleEnding(Primary) {
				t.Fatal("stopped a process whose lost output may hold a background task")
			}
			for _, row := range append(slices.Clone(notified), owed...) {
				h.executions.push(execution, "stdout", string(row.raw)+"\n")
			}
			h.eventually("the owed turn ended", func() bool {
				turns := h.eventsOf(EventAgentTurn)
				return len(turns) > 0 && turns[len(turns)-1].Data["phase"] == "completed" && turns[len(turns)-1].Data["kind"] == turnBackground
			})
			h.tick(idleTimeout + claudeWakeupWait)
			if h.idleEnding(Primary) {
				t.Fatal("stopped a gapped process on its later output")
			}
			// Its end settles what the gap hid: the next process starts
			// without it and is stopped once quiet.
			session := h.storedParticipant(Primary).ConversationID
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.claudeSessions[session] = true })
			h.executions.end(execution, 1)
			h.eventually("the next process quiet", func() bool {
				stored := h.storedParticipant(Primary)
				return !stored.Gapped && (stored.State == AgentReady || stored.State == AgentIdle) && stored.ExecutionID != execution
			})
			h.tick(idleTimeout)
			h.eventually("stopped once quiet", func() bool { return h.idleEnding(Primary) })
		})
	}
}

// listTerminals sets what execution id's CLI answers for its background
// terminals; nil answers an empty list.
func (h *harness) listTerminals(id string, answer any) {
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if f.terminals == nil {
			f.terminals = map[string]any{}
		}
		if answer == nil {
			delete(f.terminals, id)
		} else {
			f.terminals[id] = answer
		}
	})
}

// runningTerminal is the CLI's answer while command runs in the background.
func runningTerminal(command string) any {
	return map[string]any{"data": []any{map[string]any{"processId": "4242", "command": command}}, "nextCursor": nil}
}

// codexCommandOutlivesTurn runs a Codex turn whose command goes on after
// it; lost hides the command's start in a journal gap.
func (h *harness) codexCommandOutlivesTurn(id string, lost bool) {
	h.t.Helper()
	h.executions.push(id, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-B"}}}`+"\n")
	if lost {
		h.executions.lose(id, 1)
	} else {
		h.executions.push(id, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-B","item":{"id":"c9","type":"commandExecution","command":"npm run dev","status":"inProgress"}}}`+"\n")
	}
	h.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-B","status":"completed"}}}`+"\n")
	h.eventually("turn ended", func() bool {
		for _, event := range h.eventsOf(EventAgentTurn) {
			if event.TurnID == "turn-B" && event.Data["phase"] == "completed" {
				return h.snapshot().View(Primary).State == AgentReady
			}
		}
		return false
	})
}

// A Codex command that outlives its turn is background work.
// Only the CLI's list of its background terminals settles it (probe:
// thread/backgroundTerminals/list names the command while the thread is
// idle). Like a running turn, it is the conversation's activity: neither
// participant is stopped until the list is empty.
func TestCodexCommandThatOutlivesItsTurnHoldsTheIdleStop(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	execution := h.executionOf(Primary)
	h.listTerminals(execution, runningTerminal("npm run dev"))
	h.codexCommandOutlivesTurn(execution, false)
	h.tick(time.Hour)
	h.tick(time.Second)
	if h.idleEnding(Primary) || h.idleEnding(Peer) {
		t.Fatal("stopped with a command running")
	}
	h.listTerminals(execution, nil)
	h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-B","item":{"id":"c9","type":"commandExecution","status":"completed","exitCode":0}}}`+"\n")
	h.eventually("command ended", func() bool { return len(h.snapshot().Snapshot().Participants[0].ActiveTools) == 0 })
	h.tick(idleTimeout)
	h.eventually("both stopped once quiet", func() bool { return h.idleEnding(Primary) && h.idleEnding(Peer) })
}

// The CLI's list, not V1's observation, settles a Codex process's
// background terminals: a command whose start was lost in a journal gap
// holds the idle stop while the list names it; a command whose completion
// was lost does not hold it once the list is empty.
func TestCodexTerminalListOverridesWhatV1Saw(t *testing.T) {
	t.Run("start lost", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.listTerminals(id, runningTerminal("npm run dev"))
		h.codexCommandOutlivesTurn(id, true)
		if tools := h.snapshot().Snapshot().Participants[0].ActiveTools; len(tools) != 0 {
			t.Fatalf("tools %+v", tools)
		}
		for range 3 {
			h.tick(time.Hour)
		}
		if h.idleEnding(Primary) {
			t.Fatal("stopped while the CLI lists a command V1 never saw start")
		}
		h.listTerminals(id, nil)
		h.tick(terminalsRecheck)
		h.eventually("stopped once the list is empty", func() bool { return h.idleEnding(Primary) })
	})
	t.Run("completion lost", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.codexCommandOutlivesTurn(id, false)
		if tools := h.snapshot().Snapshot().Participants[0].ActiveTools; len(tools) != 1 {
			t.Fatalf("tools %+v", tools)
		}
		h.tick(time.Hour)
		h.eventually("stopped: the CLI lists nothing", func() bool { return h.idleEnding(Primary) })
	})
}

// An inspection holds only for the work it saw: an empty list answered for
// a request reserved before a tool started proves nothing, and an empty
// list loses its force once a tool starts after it.
func TestCodexTerminalListIsFencedByLaterWork(t *testing.T) {
	t.Run("work before the answer", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
		})
		h.tick(time.Hour)
		request := h.inspectionRequest(id)
		h.executions.push(id, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"sleep 600","status":"inProgress"}}}`+"\n")
		h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"data":[],"nextCursor":null}}`+"\n", request))
		h.eventually("answer applied", func() bool { return h.inspectionPending() == 0 })
		h.tick(time.Hour)
		if h.idleEnding(Primary) {
			t.Fatal("an answer to a request older than the tool's start stopped it")
		}
	})
	t.Run("work after the answer, then the partner's turn ends", func(t *testing.T) {
		h := newHarness(t, "codex", "claude")
		id, peer := h.executionOf(Primary), h.executionOf(Peer)
		session := h.snapshot().View(Peer).ConversationID
		peerRow := func(fields string) string { return `{"session_id":"` + session + `",` + fields + "}\n" }
		h.executions.push(peer, "stdout", peerRow(`"type":"system","subtype":"init","uuid":"peer-turn"`))
		h.eventually("peer working", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
		h.tick(time.Hour) // the primary's list is empty; the peer's turn holds both
		h.listTerminals(id, runningTerminal("sleep 600"))
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
		})
		h.executions.push(id, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"sleep 600","status":"inProgress"}}}`+"\n")
		h.eventually("tool seen", func() bool { return len(h.snapshot().Snapshot().Participants[0].ActiveTools) == 1 })
		h.executions.push(peer, "stdout", peerRow(`"type":"result","subtype":"success","is_error":false,"uuid":"peer-result"`))
		h.eventually("peer ready", func() bool { return h.snapshot().View(Peer).State == AgentReady })
		h.settleInspections()
		if h.idleEnding(Primary) || h.idleEnding(Peer) {
			t.Fatal("an empty list from before a command started stopped the conversation")
		}
	})
	t.Run("work after the answer", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
		m, err := h.send("k1", Primary, "never confirmed")
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("written", func() bool { return h.writesOf(id, "never confirmed") == 1 })
		stalled := func() (since *time.Time) {
			h.onRunner(func(r *runner) {
				if entry := r.entry(m.ID); entry != nil {
					since = entry.StalledSince
				}
			})
			return since
		}
		h.tick(time.Second)
		h.eventually("its wait started on the empty list", func() bool { return stalled() != nil })
		h.listTerminals(id, runningTerminal("sleep 600"))
		h.executions.push(id, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"sleep 600","status":"inProgress"}}}`+"\n")
		h.eventually("tool seen", func() bool { return len(h.snapshot().Snapshot().Participants[0].ActiveTools) == 1 })
		h.tick(time.Second)
		h.eventually("its wait reset by the listed command", func() bool { return stalled() == nil })
		h.tick(inputStallLimit)
		if got := h.message(m.ID); got.State != MessageSending {
			t.Fatalf("retired with a command running: %+v", got)
		}
	})
}

// inspectionRequest is the JSON-RPC ID of the last background-terminal
// list request written to execution id.
func (h *harness) inspectionRequest(id string) int64 {
	h.t.Helper()
	var request int64
	h.eventually("inspection written", func() bool {
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		for _, input := range h.executions.processes[id].inputs {
			var message struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(input, &message) == nil && message.Method == "thread/backgroundTerminals/list" {
				request = message.ID
			}
		}
		return request != 0
	})
	return request
}

// inspectionPending is the inspection in flight of the primary, 0 if none.
func (h *harness) inspectionPending() (rpc int64) {
	h.onRunner(func(r *runner) {
		if live := r.live[Primary.index()]; live != nil {
			rpc = live.terminals.rpc
		}
	})
	return rpc
}

// Answers that do not show an empty list keep a Codex process from being
// stopped: an error, a missing or null list, a page with more to read. A
// CLI without the method (-32601) leaves V1's own observation to decide,
// only while that is complete.
func TestCodexTerminalListAnswersThatSettleNothing(t *testing.T) {
	for name, answer := range map[string]any{
		"empty object": map[string]any{},
		"null list":    map[string]any{"data": nil},
		"more pages":   map[string]any{"data": []any{}, "nextCursor": "page-2"},
		"not a list":   map[string]any{"data": "none"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			h.listTerminals(h.executionOf(Primary), answer)
			for range 3 {
				h.tick(time.Hour)
			}
			if h.idleEnding(Primary) {
				t.Fatalf("stopped on %v", answer)
			}
		})
	}
	t.Run("error", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.refuse = map[string]map[string]any{"thread/backgroundTerminals/list": {"code": -32603, "message": "internal error"}}
		})
		for range 3 {
			h.tick(time.Hour)
		}
		if h.idleEnding(Primary) {
			t.Fatal("stopped on an error answer")
		}
	})
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("method not found, start lost %v", lost), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.refuse = map[string]map[string]any{"thread/backgroundTerminals/list": {"code": rpcMethodNotFound, "message": "method not found"}}
			})
			if lost {
				h.codexCommandOutlivesTurn(id, true)
			}
			h.tick(time.Hour)
			h.tick(time.Second)
			if lost {
				for range 3 {
					h.tick(time.Hour)
				}
				if h.idleEnding(Primary) {
					t.Fatal("stopped on an incomplete observation without the CLI's list")
				}
				return
			}
			h.eventually("stopped on a complete observation", func() bool { return h.idleEnding(Primary) })
		})
	}
}

// Unknown is never quiet: a Codex process whose list named a terminal and
// that then answers no inspection is neither stopped as idle nor retired
// for a stalled write; a usable empty list later lets both happen.
func TestUnansweredInspectionsKeepACodexProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.executionOf(Primary)
	h.listTerminals(id, runningTerminal("npm run dev"))
	h.codexCommandOutlivesTurn(id, false)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "never confirmed")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(id, "never confirmed") == 1 })
	h.tick(time.Second)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
	})
	for range 8 {
		h.tick(time.Hour)
	}
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("stopped with no usable answer: %+v", got)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
	h.listTerminals(id, nil)
	h.tick(time.Hour)
	h.tick(inputStallLimit)
	h.eventually("retired once the list is empty", func() bool { return h.message(m.ID).State == MessageUnknown })
}

// The wait of a sending message for its receipt counts
// from the last input handed to its process: a notice handed over later,
// also unconfirmed, keeps the process from being quiet for inputStallLimit
// (saved with the notice), and the wait starts after that.
func TestNoticeHandedOverRestartsTheWaitForAReceipt(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "never confirmed")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(id, "never confirmed") == 1 })
	h.tick(time.Second)
	h.tick(inputStallLimit - 10*time.Second)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	h.onRunner(func(r *runner) { r.notice(Primary, noticeMessagingResumed, "messaging works again") })
	h.eventually("notice written", func() bool { return h.writesOf(id, "messaging works again") == 1 })
	h.tick(20 * time.Second)
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("retired with a notice just handed over: %+v", got)
	}
	h.restart()
	h.attached(Primary)
	h.tick(inputStallLimit - 20*time.Second) // the notice settles: the wait starts
	h.tick(inputStallLimit - time.Second)
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("retired before its wait after the notice passed: %+v", got)
	}
	h.tick(2 * time.Second)
	h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
}

// The idle stop waits until this Manager read the process's output again:
// the output it has not read yet may show the process busy.
func TestIdleStopWaitsForTheProcessOutput(t *testing.T) {
	h := newSoloHarness(t, "claude")
	hold := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdCaughtUp = hold })
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[0].Stream
		return s != nil && s.State == StreamReconnecting
	})
	h.tick(2 * time.Hour)
	if h.idleEnding(Primary) {
		t.Fatal("stopped before its output was read")
	}
	close(hold)
	h.attached(Primary)
	h.tick(time.Second)
	if !h.idleEnding(Primary) {
		t.Fatalf("not stopped once its output was read: %+v", h.snapshot().View(Primary))
	}
}

// The retirement of a stalled write shares the idle
// rule: a background task, and the turn Claude owes once it ends, defer it.
func TestBackgroundWorkDefersTheRetirement(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	running, notified, _ := claudeBackgroundRows(t)
	push := func(rows []protocolRow) {
		for _, row := range rows {
			h.executions.push(execution, "stdout", string(row.raw)+"\n")
		}
	}
	push(running)
	h.eventually("turn ended, task running", func() bool {
		return len(h.eventsOf(EventAgentBackground)) == 1 && h.snapshot().View(Primary).State == AgentReady
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "never confirmed")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(execution, "never confirmed") == 1 })
	for range 3 {
		h.tick(inputStallLimit)
	}
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("retired with a background task running: %+v", got)
	}
	push(notified)
	h.eventually("task ended", func() bool { return len(h.eventsOf(EventAgentBackground)) == 2 })
	// The wait starts on the first tick past the owed turn's window.
	h.tick(claudeWakeupWait - time.Second)
	h.tick(2 * time.Second)
	h.tick(inputStallLimit - time.Second)
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("the wait counted the owed turn: %+v", got)
	}
	h.tick(time.Second)
	h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
}

// consumeLate makes the Claude CLI of execution id read now the input it
// was written earlier holding text: its replay and turn follow.
func (h *harness) consumeLate(id, text string) {
	h.t.Helper()
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	p := h.executions.processes[id]
	for _, input := range p.inputs {
		if bytes.Contains(input, []byte(text)) {
			h.executions.claudeLocked(p, input)
			h.executions.broadcastLocked()
			return
		}
	}
	h.t.Fatalf("%s was never written %q", id, text)
}

// Output held back by the outbox bound may hold the receipt of a sending
// message or show its process busy: nothing is stopped while it waits, and
// once the events are stored the receipt delivers the message.
func TestOutputHeldByTheOutboxBoundDefersTheRetirement(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "receipt held back")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(id, "receipt held back") == 1 })
	// Big enough that the held receipt row fits once the events are stored.
	h.onRunner(func(r *runner) { r.service.outboxLimit = 256 << 10 })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	backlogged := func() bool {
		full := false
		h.onRunner(func(r *runner) { full = r.backlogged.Load() })
		return full
	}
	for n := 0; !backlogged(); n++ {
		if n > 40 {
			t.Fatal("the outbox never reached its bound")
		}
		h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`+"\n", n, strings.Repeat("x", 50000)))
		time.Sleep(5 * time.Millisecond)
	}
	h.consumeLate(id, "receipt held back")
	for range 3 {
		h.tick(inputStallLimit)
	}
	if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
		t.Fatalf("stopped while its output waited: %+v", got)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.tick(time.Second)
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	h.executions.mu.Lock()
	cancels := len(h.executions.cancels)
	h.executions.mu.Unlock()
	if cancels != 0 {
		t.Fatalf("%d cancels", cancels)
	}
}

// The turn a finished Claude background task owes is saved with the output
// that ended the task: a Manager that restarts before that turn starts
// still waits for it, up to claudeWakeupWait.
func TestOwedWakeupSurvivesAManagerRestart(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	running, notified, _ := claudeBackgroundRows(t)
	push := func(rows []protocolRow) {
		for _, row := range rows {
			h.executions.push(execution, "stdout", string(row.raw)+"\n")
		}
	}
	push(running)
	h.eventually("turn ended, task running", func() bool {
		return len(h.eventsOf(EventAgentBackground)) == 1 && h.snapshot().View(Primary).State == AgentReady
	})
	push(notified)
	h.eventually("task end saved", func() bool { return h.storedParticipant(Primary).WakeupAt != nil })
	h.restart()
	h.attached(Primary)
	h.onRunner(func(r *runner) { r.conv.ActivityAt = h.clock.Now().Add(-idleTimeout) })
	h.tick(time.Second)
	if h.idleEnding(Primary) {
		t.Fatal("the restarted Manager stopped it before the owed turn")
	}
	h.tick(claudeWakeupWait)
	if !h.idleEnding(Primary) {
		t.Fatalf("not stopped once the owed turn's wait passed: %+v", h.snapshot().View(Primary))
	}
}

// A notice handed over by the same housekeeping that finds the conversation
// idle keeps its process from being stopped then: the notice is saved as
// handed before its write, holds the idle stop while unconfirmed, also
// across a Manager restart, and only for inputStallLimit.
func TestHandedNoticeHoldsTheIdleStop(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.lostInputAcks = 1                            // Claude: written, never read
				f.silent = map[string]bool{"turn/start": true} // Codex: never answered
			})
			h.onRunner(func(r *runner) {
				r.owe(Primary, noticeMessagingResumed, "messaging works again")
				r.dirty = true
			})
			h.tick(time.Hour)
			if written := h.inputsWith(id, "messaging works again"); written != 1 {
				t.Fatalf("notice written %d times", written)
			}
			if h.idleEnding(Primary) {
				t.Fatal("stopped in the housekeeping that handed it a notice")
			}
			if open := h.storedParticipant(Primary).Notices; len(open) != 1 || open[0].HandedAt == nil {
				t.Fatalf("stored notices %+v", open)
			}
			h.restart()
			h.attached(Primary)
			h.tick(time.Second)
			if h.idleEnding(Primary) {
				t.Fatal("stopped after a restart while its notice was unconfirmed")
			}
			h.tick(inputStallLimit)
			// Codex: once the CLI's list of background terminals answered.
			h.eventually("stopped once the notice's hold passed", func() bool { return h.idleEnding(Primary) })
		})
	}
}

// A notice whose write the runtime refused is due again: the idle check of
// the same housekeeping does not stop its process before it is handed over
// and confirmed.
func TestRefusedNoticeHoldsTheIdleStopUntilHandedOver(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
	h.onRunner(func(r *runner) {
		r.owe(Primary, noticeMessagingResumed, "messaging works again")
		r.dirty = true
	})
	h.tick(time.Hour)
	if h.idleEnding(Primary) {
		t.Fatal("stopped with a notice due")
	}
	h.tick(time.Second)
	h.eventually("notice confirmed", func() bool { return len(h.eventsOf(EventAgentNoticeDelivered)) == 1 })
	if written := h.inputsWith(id, "messaging works again"); written != 1 {
		t.Fatalf("notice written %d times", written)
	}
	// The turn the notice started ends after its receipt.
	h.eventually("its turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.tick(time.Hour)
	if !h.idleEnding(Primary) {
		t.Fatalf("not stopped once the notice was confirmed: %+v", h.snapshot().View(Primary))
	}
}

// Completing the last turn or canceling the last queued message leaves
// the agent running until the idle timeout. An output chunk can end one
// turn and begin another without any stop between the two.
func TestIdleTimeoutAfterTheLastWork(t *testing.T) {
	t.Run("turn ends", func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		id := h.executionOf(Primary)
		session := h.snapshot().View(Primary).ConversationID
		row := func(fields string) string { return `{"session_id":"` + session + `",` + fields + "}\n" }
		h.executions.push(id, "stdout", row(`"type":"system","subtype":"init","uuid":"turn-a"`))
		h.eventually("working", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
		// One chunk: the turn's end and the start of the next one.
		h.executions.push(id, "stdout", row(`"type":"result","subtype":"success","is_error":false,"uuid":"result-a"`)+row(`"type":"system","subtype":"init","uuid":"turn-b"`))
		h.eventually("next turn", func() bool { return h.snapshot().View(Primary).TurnID == "turn-b" })
		if h.idleEnding(Primary) {
			t.Fatal("stopped between the rows of one chunk")
		}
		h.executions.push(id, "stdout", row(`"type":"result","subtype":"success","is_error":false,"uuid":"result-b"`))
		h.eventually("turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
		assertIdleThreshold(t, h)
	})
	t.Run("last message canceled", func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failInputs = 1 })
		m, err := h.send("k1", Primary, "refused, then canceled")
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("waiting", func() bool { return h.message(m.ID).State == MessageAccepted && h.storedEntryOf(m.ID) != nil })
		if h.idleEnding(Primary) {
			t.Fatal("stopped with a message waiting")
		}
		if _, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, m.ID); err != nil {
			t.Fatal(err)
		}
		assertIdleThreshold(t, h)
	})
}

func assertIdleThreshold(t *testing.T, h *harness) {
	t.Helper()
	h.tick(899 * time.Second)
	if h.idleEnding(Primary) {
		t.Fatal("the agent stopped before the 900-second idle timeout")
	}
	h.tick(time.Second)
	h.eventually("stopped at the idle timeout", func() bool {
		for _, event := range h.eventsOf(EventConversationStatus) {
			if event.Data["reason"] == "idle_stopped" {
				if event.Data["idle_seconds"] != 900 {
					t.Fatalf("idle-stop event reports %v, want 900", event.Data["idle_seconds"])
				}
				return true
			}
		}
		return false
	})
}

// storedEntryOf is the stored inbox entry of message id, nil when none.
func (h *harness) storedEntryOf(id string) *InboxEntry { return storedEntry(h.stored(), id) }

// Output held back by the outbox bound is unknown until it is read: the
// housekeeping that stores the events and so reopens the bound does not
// stop a process whose held output starts a turn; once the journal is
// read to its end again, the turn is seen.
func TestHeldOutputHoldsTheIdleStopUntilItIsRead(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.onRunner(func(r *runner) { r.service.outboxLimit = 256 << 10 })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	backlogged := func() bool {
		full := false
		h.onRunner(func(r *runner) { full = r.backlogged.Load() })
		return full
	}
	for n := 0; !backlogged(); n++ {
		if n > 40 {
			t.Fatal("the outbox never reached its bound")
		}
		h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`+"\n", n, strings.Repeat("x", 50000)))
		time.Sleep(5 * time.Millisecond)
	}
	h.executions.push(id, "stdout", `{"type":"system","subtype":"init","uuid":"held-turn","session_id":"`+session+`"}`+"\n")
	h.eventually("output held", func() bool {
		held := false
		h.onRunner(func(r *runner) { held = r.heldOutput.Load() > 0 })
		return held
	})
	h.clock.Add(time.Hour)
	streams := len(h.eventsOf(EventAgentStream))
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.tick(time.Second) // stores the events: the bound reopens
	if h.idleEnding(Primary) {
		t.Fatal("stopped before its held output was read")
	}
	h.eventually("held turn seen", func() bool { return h.snapshot().View(Primary).TurnID == "held-turn" })
	h.tick(time.Second)
	if h.idleEnding(Primary) {
		t.Fatal("stopped with a turn running")
	}
	// Read to its end again, the process is quiet once its turn ends.
	h.executions.push(id, "stdout", `{"type":"result","subtype":"success","is_error":false,"uuid":"held-result","session_id":"`+session+`"}`+"\n")
	h.eventually("turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.eventually("quiet again", func() bool {
		h.tick(time.Hour)
		return h.idleEnding(Primary)
	})
	if got := len(h.eventsOf(EventAgentStream)); got != streams {
		t.Fatalf("reading the held output again published %d stream changes", got-streams)
	}
}

// An answer to V1's own inspection is not the process's
// activity, whatever chunks carry its row: a row is judged once whole.
// After a Manager restart inside the row, the answer to the earlier
// Manager's inspection is still not activity.
func TestSplitInspectionAnswerIsNotActivity(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart inside the row %v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
			})
			h.tick(time.Hour) // idle time passed: the CLI is asked
			request := h.inspectionRequest(id)
			activity := h.snapshot().ActivityAt
			encoded, _ := json.Marshal(map[string]any{"id": request, "result": runningTerminal("npm run dev")})
			answer := string(encoded) + "\n"
			cut := len(answer) / 3
			partial := func() (pending bool) {
				h.onRunner(func(r *runner) { pending = len(r.live[Primary.index()].line) > 0 })
				return pending
			}
			h.executions.push(id, "stdout", answer[:cut])
			h.executions.push(id, "stdout", answer[cut:2*cut])
			h.eventually("row begun", partial)
			if restart {
				h.restart()
				h.attached(Primary)
				h.eventually("row begun again", partial)
			}
			h.executions.push(id, "stdout", answer[2*cut:])
			// The cursor in memory: one past a row that changed nothing is saved
			// with the next change.
			memory := func() (cursor uint64, activity time.Time) {
				h.onRunner(func(r *runner) { cursor, activity = r.conv.Participant(Primary).Cursor, r.conv.ActivityAt })
				return cursor, activity
			}
			h.eventually("row applied", func() bool {
				cursor, _ := memory()
				return !partial() && cursor == h.executions.process(id).seq
			})
			if _, got := memory(); !got.Equal(activity) {
				t.Fatalf("activity %s, want %s", got, activity)
			}
		})
	}
}

// Once the journal's held result is read, the normal idle timeout
// applies to the newly completed turn.
func TestIdleTimeoutAfterHeldResultIsRead(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	row := func(fields string) string { return `{"session_id":"` + session + `",` + fields + "}\n" }
	h.executions.push(id, "stdout", row(`"type":"system","subtype":"init","uuid":"turn-a"`))
	h.eventually("working", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
	h.onRunner(func(r *runner) { r.service.outboxLimit = 256 << 10 })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	backlogged := func() bool {
		full := false
		h.onRunner(func(r *runner) { full = r.backlogged.Load() })
		return full
	}
	for n := 0; !backlogged(); n++ {
		if n > 40 {
			t.Fatal("the outbox never reached its bound")
		}
		h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`+"\n", n, strings.Repeat("x", 50000)))
		time.Sleep(5 * time.Millisecond)
	}
	h.executions.push(id, "stdout", row(`"type":"result","subtype":"success","is_error":false,"uuid":"result-a"`))
	h.eventually("output held", func() bool {
		held := false
		h.onRunner(func(r *runner) { held = r.heldOutput.Load() > 0 })
		return held
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.tick(0) // stores the events: the bound reopens
	h.eventually("held result applied", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	assertIdleThreshold(t, h)
}

// requestOf is the JSON-RPC ID of the last method request written to
// execution id.
func (h *harness) requestOf(id, method string) int64 {
	h.t.Helper()
	var request int64
	h.eventually(method+" written", func() bool {
		for _, input := range inputsWithMethod(h.t, h.executions.process(id), method) {
			request = int64(input["id"].(float64))
		}
		return request != 0
	})
	return request
}

// A Codex turn the provider confirmed (its turn/start answer
// says inProgress, before turn/started, as the probe shows) is work even
// when its start is lost in a gap: an empty list of background terminals
// does not stop it after the idle time, including after a
// Manager restart. Its end, matched by its ID, lets it stop. A steer the
// provider refuses naming another active turn makes that turn the work.
func TestCodexTurnConfirmedButNotSeenStartedIsWork(t *testing.T) {
	answered := func(t *testing.T) (*harness, string) {
		h := newSoloHarness(t, "codex")
		id := h.executionOf(Primary)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/start": true} })
		m, err := h.send("k1", Primary, "long work")
		if err != nil {
			t.Fatal(err)
		}
		request := h.requestOf(id, "turn/start")
		h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-L","status":"inProgress","items":[]}}}`+"\n", request))
		h.executions.lose(id, 1) // turn/started
		h.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-L"}}`+"\n")
		h.eventually("delivered into it", func() bool {
			got := h.message(m.ID)
			return got.State == MessageDelivered && got.TurnID != nil && *got.TurnID == "turn-L" && h.storedParticipant(Primary).Gapped
		})
		if p := h.snapshot(); p.View(Primary).State != AgentReady || !slices.Contains(p.Snapshot().Participants[0].Busy, BusyTurn) {
			t.Fatalf("participant = %s, busy %v", p.View(Primary).State, p.Snapshot().Participants[0].Busy)
		}
		return h, id
	}
	ends := func(t *testing.T, h *harness, id, turn string) {
		h.executions.push(id, "stdout", fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":%q,"status":"completed"}}}`+"\n", turn))
		h.eventually("stopped once its end is seen", func() bool {
			h.tick(time.Hour)
			return h.idleEnding(Primary)
		})
	}
	t.Run("idle time", func(t *testing.T) {
		h, id := answered(t)
		h.tick(idleTimeout)
		if h.idleEnding(Primary) {
			t.Fatal("a confirmed turn was stopped after the idle time")
		}
		ends(t, h, id, "turn-L")
	})
	t.Run("idle time, a Manager restart", func(t *testing.T) {
		h, id := answered(t)
		h.tick(time.Hour)
		h.restart()
		h.attached(Primary)
		for range 3 {
			h.tick(time.Hour)
		}
		if h.idleEnding(Primary) {
			t.Fatal("a confirmed turn was stopped after the idle time")
		}
		ends(t, h, id, "turn-L")
	})
	t.Run("its end is saved at once", func(t *testing.T) {
		h, id := answered(t)
		h.eventually("the answered turn saved", func() bool { return h.storedParticipant(Primary).TurnID == "turn-L" })
		// Nothing else left to save: no event, no trimmed outbox, no action.
		h.eventually("settled", func() bool {
			settled := false
			h.onRunner(func(r *runner) {
				if r.unpersisted() {
					_ = r.save()
				}
				settled = !r.unpersisted() && len(r.saved) == 0
			})
			return settled
		})
		h.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-L","status":"completed"}}}`+"\n")
		// No housekeeping, no other output: the end alone is saved.
		h.eventually("its end saved", func() bool {
			stored := h.storedParticipant(Primary)
			return stored.TurnID == "" && stored.Cursor == h.executions.process(id).seq
		})
		if busy := h.snapshot().Snapshot().Participants[0].Busy; slices.Contains(busy, BusyTurn) {
			t.Fatalf("busy %v after its end", busy)
		}
		h.restart()
		h.attached(Primary)
		if p := h.snapshot(); p.View(Primary).TurnID != "" || slices.Contains(p.Snapshot().Participants[0].Busy, BusyTurn) {
			t.Fatalf("after a restart: turn %q busy %v", p.View(Primary).TurnID, p.Snapshot().Participants[0].Busy)
		}
	})
	t.Run("a refusal of another target leaves it", func(t *testing.T) {
		h, _ := answered(t)
		h.onRunner(func(r *runner) {
			a := r.conv.Participant(Primary)
			if r.noTurnRuns(a, "turn-older"); a.TurnID != "turn-L" {
				t.Errorf("a refusal of an older request ended turn-L")
			}
			if r.noTurnRuns(a, "turn-L"); a.TurnID != "" {
				t.Errorf("a refusal of turn-L left it")
			}
		})
	})
	// A steer refused because no turn runs disproves the answered turn,
	// whatever the start that follows gets: a refusal, or no answer.
	for _, c := range []struct{ notice, refused, restart bool }{
		{false, true, false}, {false, true, true}, {false, false, false}, {false, false, true},
		{true, true, false}, {true, true, true}, {true, false, false}, {true, false, true},
	} {
		t.Run(fmt.Sprintf("no active turn, notice %v, start refused %v, restart %v", c.notice, c.refused, c.restart), func(t *testing.T) {
			h, id := answered(t)
			if c.refused {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.refuse = map[string]map[string]any{"turn/start": {"code": codexInternalError, "message": "internal error"}}
				})
			}
			starts := len(inputsWithMethod(t, h.executions.process(id), "turn/start"))
			var m *Message
			if c.notice {
				h.onRunner(func(r *runner) {
					a := r.conv.Participant(Primary)
					a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
					r.sendNotices(Primary)
				})
			} else {
				sent, err := h.send("k2", Primary, "after the refusal")
				if err != nil {
					t.Fatal(err)
				}
				m = &sent
			}
			h.eventually("started after the refusal", func() bool {
				return len(inputsWithMethod(t, h.executions.process(id), "turn/start")) == starts+1
			})
			h.eventually("the answered turn is over", func() bool { return h.storedParticipant(Primary).TurnID == "" })
			if c.restart {
				h.restart()
				h.attached(Primary)
			}
			// Stopped as idle, or retired for a write without a receipt.
			h.eventually("stopped", func() bool {
				h.tick(time.Hour)
				p := h.storedParticipant(Primary)
				return (p.Ending != nil && p.Ending.Action == endIdle) || p.State == AgentIdle
			})
			if m != nil {
				h.eventually("its message settled", func() bool {
					state := h.message(m.ID).State
					return state == MessageFailed || state == MessageUnknown
				})
			}
		})
	}
	for _, notice := range []bool{false, true} {
		t.Run(fmt.Sprintf("steer refused naming another active turn, notice %v", notice), func(t *testing.T) {
			h, id := answered(t)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.processes[id].turn = "turn-M" })
			steered := func() bool {
				for _, input := range inputsWithMethod(t, h.executions.process(id), "turn/steer") {
					if input["params"].(map[string]any)["expectedTurnId"] == "turn-M" {
						return true
					}
				}
				return false
			}
			if notice {
				h.onRunner(func(r *runner) {
					a := r.conv.Participant(Primary)
					a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
					r.sendNotices(Primary)
				})
				h.eventually("notice steered into the active turn", func() bool {
					delivered := false
					h.onRunner(func(r *runner) { delivered = r.conv.Participant(Primary).openNotice("notice-1") == nil })
					return delivered && steered()
				})
			} else {
				m, err := h.send("k2", Primary, "steered")
				if err != nil {
					t.Fatal(err)
				}
				h.eventually("steered into the active turn", func() bool {
					got := h.message(m.ID)
					return got.State == MessageDelivered && got.TurnID != nil && *got.TurnID == "turn-M" && steered()
				})
			}
			// turn-L's end is not the active turn's.
			h.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-L","status":"completed"}}}`+"\n")
			for range 3 {
				h.tick(time.Hour)
			}
			if h.idleEnding(Primary) {
				t.Fatal("stopped with the active turn running")
			}
			ends(t, h, id, "turn-M")
		})
	}
}

// Output of a Codex process lost while V1 knew no
// turn to run may have hidden one (a notice's turn/start answer and its
// turn/started; a turn the CLI started for an active goal). The process
// is not quiet until it ends, once the notice's handoff
// aged out, with an empty list of background terminals and after a Manager
// restart: no idle stop, no cancellation, no new process. A "no active
// turn" refusal read after the gap shows that nothing it hid runs.
func TestCodexOutputLostWhileReadyMayHideATurn(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("manager restart %v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/start": true} })
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
				r.sendNotices(Primary)
			})
			h.eventually("notice handed", func() bool { return len(inputsWithMethod(t, h.executions.process(id), "turn/start")) == 1 })
			h.executions.lose(id, 2) // its answer and turn/started
			h.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1"}}`+"\n")
			h.eventually("gap seen", func() bool {
				p := h.storedParticipant(Primary)
				return p.Gapped && p.TurnHidden && p.State == AgentReady && p.TurnID == ""
			})
			if busy := h.snapshot().Snapshot().Participants[0].Busy; !slices.Contains(busy, BusyTurn) {
				t.Fatalf("busy %v: the turn the gap may hide is not shown", busy)
			}
			if restart {
				h.restart()
				h.attached(Primary)
			}
			for range 3 {
				h.tick(time.Hour) // past the notice's handoff wait
			}
			h.settleInspections()
			h.tick(time.Hour)
			cancels := 0
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { cancels = len(f.cancels) })
			if h.idleEnding(Primary) || cancels != 0 || h.storedParticipant(Primary).ExecutionID != id {
				t.Fatalf("a process whose lost output may hold a turn was stopped: ending %v, cancels %d", h.idleEnding(Primary), cancels)
			}
			// Which turn runs is not known: a cancel is not a noop, and an
			// interrupt message is not ordinary input.
			if o, err := h.cancel("c-hidden", Primary, ""); !errors.Is(err, ErrTurnUnknown) {
				t.Fatalf("cancel beside a hidden turn = %+v, %v", o, err)
			}
			if _, err := h.sendInterrupt("k-hidden", Primary, "interrupt it"); !errors.Is(err, ErrTurnUnknown) {
				t.Fatalf("interrupt message beside a hidden turn: %v", err)
			}
			if writes := inputsWithMethod(t, h.executions.process(id), "turn/interrupt"); len(writes) != 0 || h.writesOf(id, "interrupt it") != 0 {
				t.Fatalf("written beside a hidden turn: interrupts %d", len(writes))
			}
			if restart {
				// The process's end settles what the gap hid: the next process
				// starts without it and is stopped once quiet.
				h.executions.end(id, 1)
				h.eventually("the next process quiet", func() bool {
					p := h.storedParticipant(Primary)
					return !p.TurnHidden && p.ExecutionID != id && (p.State == AgentReady || p.State == AgentIdle)
				})
				h.settleInspections()
				h.eventually("stopped once quiet", func() bool {
					h.tick(time.Hour)
					return h.idleEnding(Primary)
				})
				return
			}
			// A steer the provider refuses because no turn runs settles it
			// (the start that follows is refused: no turn of it clears it).
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.silent = nil
				f.refuse = map[string]map[string]any{"turn/steer": {"code": codexInvalidRequest, "message": "no active turn to steer"},
					"turn/start": {"code": codexInternalError, "message": "internal error"}}
			})
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.TurnID = "turn-gone" // a steer target, as a refusal named it
			})
			_, err := h.send("k1", Primary, "after the gap")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("no turn hidden", func() bool { return !h.storedParticipant(Primary).TurnHidden })
			if o, err := h.cancel("c-after", Primary, ""); err != nil || o.State != OperationNoop {
				t.Fatalf("cancel once no turn runs = %+v, %v", o, err)
			}
			if starts := inputsWithMethod(t, h.executions.process(id), "turn/start"); len(starts) > 2 {
				t.Fatalf("starts %d", len(starts))
			}
		})
	}
}

// A second gap beside another turn than the one that ran through the
// first, or with none, leaves only the process's end to settle what the
// gaps hid; one beside the same turn keeps that turn's end as the proof.
func TestCodexSecondGapKeepsTheHiddenTurnUntilTheProcessEnds(t *testing.T) {
	a := Participant{Spec: AgentSpec{Kind: agents.Codex}, State: AgentWorking, TurnID: "turn-A"}
	a.hideTurn()
	a.hideTurn()
	if !a.TurnHidden || a.TurnHiddenUntil != "turn-A" {
		t.Fatalf("a second gap beside the same turn: %+v", a)
	}
	a.TurnID = "turn-B"
	a.hideTurn()
	if a.hiddenTurnEnded("turn-B", true); !a.TurnHidden || a.TurnHiddenUntil != "" {
		t.Fatalf("a gap beside another turn must wait for the process end: %+v", a)
	}
	b := Participant{Spec: AgentSpec{Kind: agents.Codex}, State: AgentReady}
	if b.hideTurn(); !b.TurnHidden || b.TurnHiddenUntil != "" || !b.turnUnknown() {
		t.Fatalf("a gap with no turn known: %+v", b)
	}
	if b.hiddenTurnEnded("turn-X", false); !b.TurnHidden {
		t.Fatal("a synthetic end settled it")
	}
	c := Participant{Spec: AgentSpec{Kind: agents.Claude}, State: AgentWorking, TurnID: "u1"}
	if c.hideTurn(); c.TurnHidden || c.turnUnknown() {
		t.Fatal("a Claude gap is backgroundUnknown, not a hidden turn")
	}
}

// After a gap beside the observed turn, a steer
// refusal naming another active turn B moves the proof to B; B's end, the
// end of the turn the provider named (PendingTurn), settles what the gap
// hid, also after a Manager restart, and the process is stopped once quiet.
func TestEndOfTheNamedTurnAfterAGapSettlesTheHiddenTurn(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.holdTurns(Primary)
			observed := h.runningTurn("k0", "first")
			h.executions.lose(id, 1)
			h.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1"}}`+"\n")
			h.eventually("gap beside the observed turn", func() bool {
				p := h.storedParticipant(Primary)
				return p.TurnHidden && p.TurnHiddenUntil == observed
			})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/steer": true} })
			steer := h.steerNotice(id)
			h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"error":{"code":-32600,"message":"expected active turn id `+"`%s`"+` but found `+"`turn-B`"+`"}}`+"\n", steer, observed))
			h.eventually("named turn stored", func() bool {
				p := h.storedParticipant(Primary)
				return p.PendingTurn == "turn-B" && p.TurnHiddenUntil == "turn-B"
			})
			if restart {
				h.restart()
				h.attached(Primary)
			}
			h.executions.mu.Lock()
			h.executions.processes[id].turn = ""
			h.executions.mu.Unlock()
			h.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-B","status":"completed"}}}`+"\n")
			h.eventually("settled", func() bool {
				p := h.storedParticipant(Primary)
				return p.PendingTurn == "" && p.State == AgentReady && p.TurnID == "" && !p.TurnHidden
			})
			h.settleInspections()
			h.eventually("stopped once quiet", func() bool {
				h.tick(time.Hour)
				return h.idleEnding(Primary)
			})
		})
	}
}
