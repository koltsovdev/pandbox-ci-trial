package conversation

import (
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/execution"
	"slices"
	"strings"
	"testing"
)

// The live Claude CLI names each turn by its init row and closes it with a
// result that lists the messages it consumed and its figures.
func TestClaudeTurnIsNamedByItsInitRowAndClosedByItsResult(t *testing.T) {
	h := newSoloHarness(t, "claude")
	sent, err := h.send(freshKey(), Primary, "fix the bug")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("turn completed", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
	started, completed := h.eventsOf(EventAgentTurn)[0], h.eventsOf(EventAgentTurn)[1]
	if started.TurnID != "init-1" || started.Data["phase"] != "started" || started.Data["kind"] != turnUser || !slices.Equal(started.Data["message_ids"].([]string), []string{id}) {
		t.Fatalf("turn started = %+v", started)
	}
	usage, _ := completed.Data["usage"].(map[string]any)
	if completed.TurnID != "init-1" || completed.Data["status"] != "completed" || completed.Data["duration_ms"] != int64(1200) || usage["input_tokens"] == nil ||
		completed.Data["model"] != catalogModel("claude") || completed.Data["effort"] != "high" || !slices.Equal(completed.Data["message_ids"].([]string), []string{id}) {
		t.Fatalf("turn completed = %+v", completed)
	}
	for _, tool := range h.eventsOf(EventAgentTool) {
		if tool.TurnID != "init-1" {
			t.Fatalf("tool outside its turn: %+v", tool)
		}
	}
	if tools := h.eventsOf(EventAgentTool); tools[1].Data["name"] != "Bash" || tools[1].Data["input"] != "ls" {
		t.Fatalf("a completed tool names what ran: %+v", tools[1])
	}
	if a := h.snapshot().View(Primary); a.TurnID != "" || len(a.ActiveTools) != 0 {
		t.Fatalf("closed turn left state behind: %+v", a)
	}
}

// A Codex turn/completed of an earlier turn must not end the running one;
// running tools are in the snapshot until they end.
func TestCodexStaleCompletionAndActiveTools(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	h.executions.mu.Lock()
	h.executions.processes[execution].hold = true
	h.executions.mu.Unlock()
	if _, err := h.send(freshKey(), Primary, "build it"); err != nil {
		t.Fatal(err)
	}
	h.eventually("turn running", func() bool { return h.snapshot().View(Primary).State == AgentWorking })
	h.executions.push(execution, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"c2","type":"commandExecution","command":"make test","status":"inProgress","startedAtMs":1762387200000}}}`+"\n")
	h.executions.push(execution, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-0","status":"completed"}}}`+"\n")
	// One snapshot that read both lines: the turn's own c2 runs and the
	// stale completion was applied. The fake's turn start opens and ends
	// its own c1 before them, so "one active tool" alone could be c1.
	read := h.executions.process(execution).seq
	var running ParticipantSnapshot
	h.eventually("c2 active, stale completion read", func() bool {
		p := h.snapshot()
		running = p.Snapshot().Participants[0]
		return p.View(Primary).Cursor >= read && slices.ContainsFunc(running.ActiveTools, func(tool ActiveTool) bool { return tool.ID == "c2" })
	})
	if running.State != AgentWorking || running.Turn == nil || running.Turn.ID != "turn-1" || len(running.ActiveTools) != 1 || running.ActiveTools[0].Input != "make test" || running.ActiveTools[0].StartedAt == nil {
		t.Fatalf("running = %+v", running)
	}
	h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"c2","type":"commandExecution","status":"completed","exitCode":2,"durationMs":40}}}`+"\n")
	h.eventually("tool ended", func() bool { return len(h.snapshot().Snapshot().Participants[0].ActiveTools) == 0 })
	tools := h.eventsOf(EventAgentTool)
	last := tools[len(tools)-1]
	if last.Data["phase"] != "completed" || last.Data["input"] != "make test" || last.Data["exit_code"] != 2 || last.Data["started_at"] == nil || last.TurnID != "turn-1" {
		t.Fatalf("completed tool = %+v", last)
	}
	h.executions.mu.Lock()
	h.executions.completeTurnLocked(h.executions.processes[execution])
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
	h.eventually("turn completed", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	turns := h.eventsOf(EventAgentTurn)
	if len(turns) != 2 || turns[1].TurnID != "turn-1" || turns[1].Data["status"] != "completed" {
		t.Fatalf("turns = %+v", turns)
	}
}

// Recorded live output (testdata/protocol): a Codex command of turn T1 ends
// after T1 did, while T2 runs. Its end names T1 and leaves T2 alone.
func TestCodexItemOfAnEarlierTurnKeepsItsTurn(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	var rows []protocolRow
	for _, row := range loadProtocol(t, "codex-background-terminal") {
		if row.out() && row.fields["method"] != nil {
			rows = append(rows, row)
		}
	}
	thread := rows[0].fields["params"].(map[string]any)["thread"].(map[string]any)["id"].(string)
	push := func(raw string) {
		h.executions.push(execution, "stdout", strings.ReplaceAll(raw, thread, "thread-1")+"\n")
	}
	late := slices.IndexFunc(rows, func(row protocolRow) bool {
		item, _ := row.fields["params"].(map[string]any)["item"].(map[string]any)
		return row.fields["method"] == "item/completed" && item["type"] == "commandExecution"
	})
	first := ""
	for _, row := range rows[:late] {
		if row.fields["method"] == "turn/started" {
			first = row.fields["params"].(map[string]any)["turn"].(map[string]any)["id"].(string)
		}
		push(string(row.raw))
	}
	h.eventually("T1 completed", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
	if tools := h.snapshot().Snapshot().Participants[0].ActiveTools; len(tools) != 1 || tools[0].TurnID != first {
		t.Fatalf("the background command is still running in T1: %+v", tools)
	}
	push(`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-T2"}}}`)
	h.eventually("T2 running", func() bool { return h.snapshot().View(Primary).TurnID == "turn-T2" })
	push(string(rows[late].raw))
	h.eventually("late completion", func() bool {
		tools := h.eventsOf(EventAgentTool)
		return len(tools) > 0 && tools[len(tools)-1].Data["phase"] == "completed"
	})
	tools := h.eventsOf(EventAgentTool)
	if done := tools[len(tools)-1]; done.TurnID != first || done.Data["exit_code"] == nil || done.Data["started_at"] == nil {
		t.Fatalf("late completion = %+v", done)
	}
	// An item whose start V1 never saw (lost in a gap) is still T1's: the
	// provider names its turn.
	push(`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"` + first + `","item":{"id":"call_lost","type":"commandExecution","command":"sleep 1","status":"completed","exitCode":0}}}`)
	h.eventually("unseen completion", func() bool { return len(h.eventsOf(EventAgentTool)) == len(tools)+1 })
	if done := h.eventsOf(EventAgentTool)[len(tools)]; done.TurnID != first || done.Data["tool_id"] != "call_lost" {
		t.Fatalf("unseen completion = %+v", done)
	}
	if a := h.snapshot().View(Primary); a.TurnID != "turn-T2" || a.State != AgentWorking || len(a.ActiveTools) != 0 {
		t.Fatalf("T2 after the late completions = %+v", a)
	}
}

// Recorded output loses the end of one Claude turn and the start of the
// next: V1 closes the open turn as unknown when the next init names another
// turn, flags a turn whose output was lost, and never opens a turn from an
// assistant row on its own.
func TestClaudeTurnBoundariesAcrossLostOutput(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	push := func(fields map[string]any) {
		fields["session_id"] = session
		encoded, _ := json.Marshal(fields)
		h.executions.push(execution, "stdout", string(encoded)+"\n")
	}
	assistant := map[string]any{"type": "assistant", "uuid": "a0", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "replayed"}}}}
	push(assistant)
	h.eventually("text", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	if turns := h.eventsOf(EventAgentTurn); len(turns) != 0 || h.snapshot().View(Primary).State != AgentReady {
		t.Fatalf("an assistant row opened a turn: %+v", turns)
	}
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-A", "user_message_uuids": []string{}})
	h.eventually("turn A", func() bool { return h.snapshot().View(Primary).TurnID == "turn-A" })
	h.executions.lose(execution, 2) // the result of A and more are gone
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-B", "user_message_uuids": []string{}})
	h.eventually("turn B", func() bool { return h.snapshot().View(Primary).TurnID == "turn-B" })
	turns := h.eventsOf(EventAgentTurn)
	if len(turns) != 3 || turns[1].TurnID != "turn-A" || turns[1].Data["status"] != "unknown" || turns[1].Data["reason"] != "end_not_observed" || turns[1].Data["output_gap"] != true {
		t.Fatalf("turn A = %+v", turns)
	}
	push(map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 10})
	h.eventually("turn B completed", func() bool { return len(h.eventsOf(EventAgentTurn)) == 4 })
	if b := h.eventsOf(EventAgentTurn)[3]; b.TurnID != "turn-B" || b.Data["status"] != "completed" || b.Data["output_gap"] != nil || b.Data["kind"] != turnBackground {
		t.Fatalf("turn B = %+v", b)
	}
}

// Lost output swallows the end of Claude turn A and the start of turn B; the
// next result is B's. A ends unknown and does not take B's figures.
func TestClaudeTurnDoesNotTakeALaterTurnsResult(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	push := func(fields map[string]any) {
		fields["session_id"] = session
		encoded, _ := json.Marshal(fields)
		h.executions.push(execution, "stdout", string(encoded)+"\n")
	}
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-A", "user_message_uuids": []string{"message-a"}})
	h.eventually("turn A", func() bool { return h.snapshot().View(Primary).TurnID == "turn-A" })
	h.executions.lose(execution, 2) // result A and init B
	push(map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 99, "total_cost_usd": 0.5,
		"usage": map[string]any{"input_tokens": 7}, "user_message_uuids": []string{"message-b"}})
	h.eventually("turn A ended", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
	a := h.eventsOf(EventAgentTurn)[1]
	if a.TurnID != "turn-A" || a.Data["status"] != "unknown" || a.Data["reason"] != "end_not_observed" || a.Data["duration_ms"] != nil || a.Data["usage"] != nil ||
		!slices.Equal(a.Data["message_ids"].([]string), []string{"message-a"}) || a.Data["output_gap"] != true {
		t.Fatalf("turn A took B's result: %+v", a)
	}
	if p := h.snapshot().View(Primary); p.State != AgentReady || p.TurnID != "" {
		t.Fatalf("after B's result = %+v", p)
	}

	// The same loss, but the result names A's message: it is A's end.
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-C", "user_message_uuids": []string{"message-c"}})
	h.eventually("turn C", func() bool { return h.snapshot().View(Primary).TurnID == "turn-C" })
	h.executions.lose(execution, 1)
	push(map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 42, "user_message_uuids": []string{"message-c"}})
	h.eventually("turn C ended", func() bool { return len(h.eventsOf(EventAgentTurn)) == 4 })
	if c := h.eventsOf(EventAgentTurn)[3]; c.TurnID != "turn-C" || c.Data["status"] != "completed" || c.Data["duration_ms"] != int64(42) || c.Data["output_gap"] != true {
		t.Fatalf("turn C = %+v", c)
	}
}

// A line longer than V1 holds is an output gap like any other: the open turn
// is marked.
func TestTooLongLineMarksTheOpenTurn(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.executions.push(execution, "stdout", `{"type":"system","subtype":"init","uuid":"turn-L","user_message_uuids":["m"],"session_id":"`+session+`"}`+"\n")
	h.eventually("turn", func() bool { return h.snapshot().View(Primary).TurnID == "turn-L" })
	h.executions.push(execution, "stdout", strings.Repeat("x", lineLimit+1))
	h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
	if gap := h.eventsOf(EventAgentOutputGap)[0]; gap.Data["reason"] != "line_too_long" || !h.snapshot().View(Primary).TurnGap {
		t.Fatalf("gap = %+v", gap)
	}
}

// After lost output, the end of another Codex turn (replayed or newer) does
// not end the open one; the next turn start does, as unknown.
func TestCodexEndOfAnotherTurnAfterAGapKeepsTheOpenTurn(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	push := func(line string) { h.executions.push(execution, "stdout", line+"\n") }
	push(`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-A"}}}`)
	h.eventually("turn A", func() bool { return h.snapshot().View(Primary).TurnID == "turn-A" })
	h.executions.lose(execution, 2)
	push(`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-0","status":"completed","durationMs":5}}}`)
	push(`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-A","item":{"id":"m","type":"agentMessage","text":"still A"}}}`)
	h.eventually("A goes on", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	if a := h.snapshot().View(Primary); a.TurnID != "turn-A" || a.State != AgentWorking || len(h.eventsOf(EventAgentTurn)) != 1 {
		t.Fatalf("the open turn ended: %+v", a)
	}
	push(`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-C"}}}`)
	h.eventually("turn C", func() bool { return h.snapshot().View(Primary).TurnID == "turn-C" })
	if a := h.eventsOf(EventAgentTurn)[1]; a.TurnID != "turn-A" || a.Data["status"] != "unknown" || a.Data["duration_ms"] != nil || a.Data["output_gap"] != true {
		t.Fatalf("turn A = %+v", a)
	}
}

// Output the runtime no longer holds is published as a gap, and V1's
// reconnects to the runtime journal as stream events.
func TestOutputGapAndStreamReconnectArePublished(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	streams := func() []Event { return h.eventsOf(EventAgentStream) }
	h.eventually("first attach", func() bool { return len(streams()) == 1 })
	if first := streams()[0]; first.Data["state"] != StreamAttached || first.Data["runtime_incarnation"] != "runtime-1" || first.ExecutionID != execution {
		t.Fatalf("first attach = %+v", first)
	}
	before := h.snapshot().View(Primary).Cursor
	h.executions.lose(execution, 3)
	h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","item":{"id":"m9","type":"agentMessage","text":"after the gap"}}}`+"\n")
	h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 && len(h.eventsOf(EventAgentText)) == 1 })
	gap := h.eventsOf(EventAgentOutputGap)[0]
	if gap.Data["from_cursor"] != before+1 || gap.Data["through_cursor"] != before+3 || gap.Data["reason"] != "retention_expired" || gap.ExecutionID != execution {
		t.Fatalf("gap = %+v", gap)
	}

	// The connection to the same runtime drops; its backlog takes long to
	// read. No attach (no "restored") before the backlog is read to the end.
	reconnect := func(incarnation string, missed string) {
		t.Helper()
		hold := make(chan struct{})
		h.executions.mu.Lock()
		h.executions.holdCaughtUp = hold
		h.executions.mu.Unlock()
		events, texts := len(streams()), len(h.eventsOf(EventAgentText))
		h.executions.reconnect(incarnation)
		h.eventually("reconnecting", func() bool { return len(streams()) == events+1 })
		h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","item":{"id":"`+missed+`","type":"agentMessage","text":"missed while away"}}}`+"\n")
		h.eventually("backlog read", func() bool { return len(h.eventsOf(EventAgentText)) == texts+1 })
		if all, stream := streams(), h.snapshot().Snapshot().Participants[0].Stream; len(all) != events+1 || all[events].Data["state"] != StreamReconnecting || stream.State != StreamReconnecting {
			t.Fatalf("attached before caught_up: %+v %+v", all, stream)
		}
		close(hold)
		h.eventually("reattached", func() bool { return len(streams()) == events+2 })
		if attached := streams()[events+1]; attached.Data["state"] != StreamAttached || attached.Data["runtime_incarnation"] != incarnation ||
			h.snapshot().Snapshot().Participants[0].Stream.RuntimeIncarnation != incarnation {
			t.Fatalf("reattached = %+v", attached)
		}
		if text := h.eventsOf(EventAgentText); len(text) != texts+1 {
			t.Fatalf("a reconnect must not replay published output: %+v", text)
		}
	}
	reconnect("runtime-1", "m10")
	// The runtime restarted meanwhile: the attach names the new one.
	reconnect("runtime-2", "m11")
}

// A gap is applied before the next frame and the reader's reconnect cursor
// moves past it: a reconnect after a gap at the quiet tail of the output
// reads after the lost range, and the gap is published once. A gap whose
// save failed is read again by the next Manager from the stored cursor
// and published then.
func TestGapIsReadOnceAcrossReconnectsAndManagerRestarts(t *testing.T) {
	for _, then := range []string{"reconnect", "failed save, manager restart"} {
		t.Run(then, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			id := h.executionOf(Primary)
			h.attached(Primary)
			if then != "reconnect" {
				h.fault(func(m *memoryRepository, _ *fakeExecutions) {
					m.failReplace = func(p Conversation) bool { return p.Participants[0].Cursor >= 5 }
				})
			}
			h.executions.lose(id, 5) // nothing follows it yet
			h.eventually("gap applied", func() bool {
				applied := false
				h.onRunner(func(r *runner) { applied = r.conv.Participant(Primary).Cursor == 5 })
				return applied
			})
			if then == "reconnect" {
				h.executions.reconnect("runtime-1")
				h.eventually("read again after the gap", func() bool {
					h.executions.mu.Lock()
					defer h.executions.mu.Unlock()
					calls := h.executions.streamAfter[id]
					return len(calls) >= 2 && calls[len(calls)-1] == 5
				})
			} else {
				// The save fails for the Manager that read the gap only: the
				// next one starts with the store working.
				h.restartAfter(func() {
					h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
				})
				h.eventually("gap stored by the next Manager", func() bool { return h.storedParticipant(Primary).Cursor == 5 })
			}
			h.executions.push(id, "stdout", `{"type":"system","subtype":"status"}`+"\n")
			h.eventually("output after the gap applied", func() bool {
				applied := false
				h.onRunner(func(r *runner) { applied = r.conv.Participant(Primary).Cursor == 6 })
				return applied
			})
			// A runtime that delivers the same gap again changes nothing.
			h.onRunner(func(r *runner) {
				r.outputGap(Primary, r.conv.Participant(Primary).Generation, execution.StreamGap{MissingFrom: 1, MissingThrough: 5, Reason: "retention_expired"})
			})
			if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 1 || gaps[0].Data["through_cursor"] != uint64(5) {
				t.Fatalf("gap events %+v:\n%s", gaps, h.describeEvents())
			}
		})
	}
}

// A Claude receipt names the turn its message joined only when that is
// proven: the open turn's start listed it, or none of that turn's output
// was lost. After a gap that may have hidden the end of the open turn and
// the start of the next, the message is delivered into an unknown turn.
func TestClaudeReceiptAfterAGapNamesOnlyAProvenTurn(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	push := func(fields map[string]any) {
		fields["session_id"] = session
		encoded, _ := json.Marshal(fields)
		h.executions.push(execution, "stdout", string(encoded)+"\n")
	}
	written := func(text string) Message {
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
		m, err := h.send(text, Primary, text)
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("written", func() bool { return h.writesOf(execution, text) == 1 })
		return m
	}
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-A", "user_message_uuids": []string{"message-a"}})
	h.eventually("turn A", func() bool { return h.snapshot().View(Primary).TurnID == "turn-A" })
	b := written("for turn B")
	h.executions.lose(execution, 1) // B's start, which listed it
	push(map[string]any{"type": "user", "uuid": b.ID, "isReplay": true, "message": map[string]any{"role": "user", "content": "for turn B"}})
	h.eventually("b delivered", func() bool { return h.message(b.ID).State == MessageDelivered })
	if got := h.message(b.ID).TurnID; got != nil {
		t.Fatalf("delivered into %q, a turn its start may not have been", *got)
	}

	// The open turn's start lists the message: proven despite the gap.
	push(map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": "result-B"})
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	c := written("for turn C")
	push(map[string]any{"type": "system", "subtype": "init", "uuid": "turn-C", "user_message_uuids": []string{c.ID}})
	h.eventually("turn C", func() bool { return h.snapshot().View(Primary).TurnID == "turn-C" })
	h.executions.lose(execution, 1)
	push(map[string]any{"type": "user", "uuid": c.ID, "isReplay": true, "message": map[string]any{"role": "user", "content": "for turn C"}})
	h.eventually("c delivered", func() bool { return h.message(c.ID).State == MessageDelivered })
	if got := h.message(c.ID).TurnID; got == nil || *got != "turn-C" {
		t.Fatalf("delivered into %v, want turn-C", got)
	}
}

// A damaged JSON row is lost output, visibly, like a gap;
// an ordinary non-JSON line and valid JSON V1 does not read are not. The
// rows around it are applied.
func TestAMalformedRowIsAGapAndAWarningLineIsNot(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	text := func(s string) string {
		return `{"type":"assistant","session_id":"` + session + `","message":{"content":[{"type":"text","text":"` + s + `"}]}}` + "\n"
	}
	h.executions.push(execution, "stdout", `{"type":"system","subtype":"init","uuid":"turn-M","user_message_uuids":["m"],"session_id":"`+session+`"}`+"\n")
	h.eventually("turn", func() bool { return h.snapshot().View(Primary).TurnID == "turn-M" })
	h.executions.push(execution, "stdout", "warning: not a protocol row\n"+`{"type":"not_read_by_v1"}`+"\n"+text("before"))
	h.eventually("before", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 0 || h.snapshot().View(Primary).TurnGap {
		t.Fatalf("an ordinary line is a gap:\n%s", h.describeEvents())
	}
	h.executions.push(execution, "stdout", `{"type":"system","subtype":"task_started","task_id":"t1"`+"\n"+text("after"))
	h.eventually("after", func() bool { return len(h.eventsOf(EventAgentText)) == 2 })
	gaps := h.eventsOf(EventAgentOutputGap)
	if len(gaps) != 1 || gaps[0].Data["reason"] != "malformed_row" || !h.snapshot().View(Primary).TurnGap || !h.storedParticipant(Primary).Gapped {
		t.Fatalf("events:\n%s", h.describeEvents())
	}
}

// Output a process left in an unfinished last line is
// lost, visibly, in the save of its end; its open turn is marked.
func TestAnUnfinishedLastLineIsAGapAtTheProcessEnd(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	h.executions.push(execution, "stdout", `{"type":"system","subtype":"init","uuid":"turn-U","user_message_uuids":["m"],"session_id":"`+session+`"}`+"\n")
	h.eventually("turn", func() bool { return h.snapshot().View(Primary).TurnID == "turn-U" })
	h.executions.push(execution, "stdout", `{"type":"result","subtype":"success"`)
	h.executions.push(execution, "stdout", `,"is_error":false`)
	h.executions.mu.Lock()
	last := h.executions.processes[execution].seq
	h.executions.mu.Unlock()
	h.eventually("tail read", func() bool {
		read := false
		h.onRunner(func(r *runner) { read = r.live[Primary.index()].lineThrough == last })
		return read
	})
	if len(h.eventsOf(EventAgentOutputGap)) != 0 {
		t.Fatal("a line not finished yet is a gap")
	}
	cursor := h.storedParticipant(Primary).Cursor
	h.executions.end(execution, 1)
	h.eventually("turn ended", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
	gaps := h.eventsOf(EventAgentOutputGap)
	if len(gaps) != 1 || gaps[0].Data["reason"] != "unfinished_line" || gaps[0].Data["from_cursor"] != cursor+1 || gaps[0].Data["through_cursor"] != last || cursor+1 >= last {
		t.Fatalf("events:\n%s", h.describeEvents())
	}
	if turn := h.eventsOf(EventAgentTurn)[1]; turn.TurnID != "turn-U" || turn.Data["output_gap"] != true {
		t.Fatalf("turn = %+v", turn)
	}
}

// Every lost row in a chunk is lost
// observation, not only the first. A damaged row while turn A runs, A's
// native end, then another damaged row (which may have held B's start)
// leave the process with a hidden turn of unknown ID, under one gap event.
func TestEachMalformedRowOfAChunkHidesATurn(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	observed := h.runningTurn("k0", "first")
	h.executions.mu.Lock()
	h.executions.processes[id].turn = ""
	h.executions.mu.Unlock()
	damaged := `{"method":"turn/started","params":` + "\n"
	ended := `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"` + observed + `","status":"completed"}}}` + "\n"
	h.executions.push(id, "stdout", damaged+ended+damaged)
	h.eventually("ended", func() bool { return h.storedParticipant(Primary).State == AgentReady })
	// A save writes the state before it publishes its events.
	h.eventually("gap published", func() bool { return len(h.eventsOf(EventAgentOutputGap)) > 0 })
	if p := h.storedParticipant(Primary); !p.TurnHidden || p.TurnHiddenUntil != "" {
		t.Fatalf("hidden %v until %q after a damaged row past the end", p.TurnHidden, p.TurnHiddenUntil)
	}
	if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 1 || gaps[0].Data["reason"] != "malformed_row" {
		t.Fatalf("events:\n%s", h.describeEvents())
	}
}
