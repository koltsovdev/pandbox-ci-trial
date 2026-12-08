package conversation

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// Claude stream-json regression tests over live-protocol transcripts (see
// protocol_test.go).

// Claude: a stdin message's replay carries our uuid and is emitted when the
// CLI consumes the message, not when it reads it. With priority "next" in the
// middle of a tool, the second message is consumed after the tool result
// within the same turn: one result row for both. User input and a partner
// message behave alike.
func TestClaudeProtocolNextMessageIsConsumedAfterTheRunningTool(t *testing.T) {
	for _, from := range []string{"human", "peer"} {
		t.Run(from, func(t *testing.T) {
			rows := loadProtocol(t, "claude-next-mid-tool-"+from)
			var sent, replays []string
			for _, row := range rows {
				if row.str("type") == "user" && !row.out() {
					sent = append(sent, row.str("uuid"))
				}
				if row.str("type") == "user" && row.out() && row.fields["isReplay"] == true {
					replays = append(replays, row.str("uuid"))
				}
			}
			if len(sent) != 2 || !slices.Equal(sent, replays) {
				t.Fatalf("sent %v, replayed %v: want both replayed in order", sent, replays)
			}
			observations := observeAll(rows, parseClaude, 0)
			first := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsDelivered && o.messageID == sent[0] })
			toolDone := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsTool && o.tool.Phase == "completed" })
			second := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsDelivered && o.messageID == sent[1] })
			if first < 0 || toolDone < 0 || second < 0 || !(first < toolDone && toolDone < second) {
				t.Fatalf("delivered A=%d, tool completed=%d, delivered B=%d; want A < tool < B", first, toolDone, second)
			}
			completions := 0
			for _, o := range observations {
				if o.kind == obsTurnCompleted {
					completions++
				}
			}
			if completions != 1 {
				t.Fatalf("turn completions = %d, want one turn for both messages", completions)
			}
			// command_lifecycle names our uuid: queued at receipt, started at consumption.
			var states []string
			for _, row := range rows {
				if row.str("type") == "command_lifecycle" && row.str("command_uuid") == sent[1] {
					states = append(states, row.str("state"))
				}
			}
			if !slices.Equal(states, []string{"queued", "started", "completed"}) {
				t.Fatalf("lifecycle of B = %v", states)
			}
		})
	}
}

// Claude: "now" is not a cancel. From the user (origin human) it moves the
// running tool to the background, where the task goes on; from the partner
// it aborts the tool. Both end the turn with terminal_reason aborted_tools
// and run a new turn for the message.
func TestClaudeProtocolNowBackgroundsOrAbortsTheRunningTool(t *testing.T) {
	for from, want := range map[string]string{"human": "background", "peer": "aborted"} {
		t.Run(from, func(t *testing.T) {
			rows := loadProtocol(t, "claude-now-mid-tool-"+from)
			var toolResult string
			var reasons []string
			for _, row := range rows {
				if !row.out() {
					continue
				}
				if row.str("type") == "result" {
					reasons = append(reasons, row.str("terminal_reason"))
				}
				if row.str("type") == "user" && toolResult == "" {
					for _, o := range parseClaude(row.raw) {
						if o.kind == obsTool && o.tool.Phase == "completed" {
							toolResult = o.tool.Output
						}
					}
				}
			}
			if !strings.Contains(strings.ToLower(toolResult), want) {
				t.Fatalf("tool result %q, want it %s", toolResult, want)
			}
			if !slices.Equal(reasons, []string{"aborted_tools", "completed"}) {
				t.Fatalf("terminal reasons = %v", reasons)
			}
		})
	}
}

// Claude: an interrupt naming messages (for_user_message_uuids) is the
// provider-side compare-and-cancel: a turn without them is "spared" and goes
// on, the named turn is "stopped", and after its end the answer is "idle".
func TestClaudeProtocolTargetedInterrupt(t *testing.T) {
	rows := loadProtocol(t, "claude-targeted-interrupt")
	answers := map[string]string{}
	var targets [][]any
	for _, row := range rows {
		if !row.out() && row.str("type") == "control_request" {
			request := row.fields["request"].(map[string]any)
			targets = append(targets, request["for_user_message_uuids"].([]any))
		}
		if row.str("type") == "control_response" {
			response := row.fields["response"].(map[string]any)
			answers[response["request_id"].(string)] = response["response"].(map[string]any)["turn"].(string)
		}
	}
	if answers["stale-1"] != "spared" || answers["target-1"] != "stopped" || answers["idle-1"] != "idle" || len(targets) != 3 {
		t.Fatalf("answers = %v targets = %v", answers, targets)
	}
	var subtypes []string
	for _, row := range rows {
		if row.out() && row.str("type") == "result" {
			subtypes = append(subtypes, row.str("subtype"))
		}
	}
	if !slices.Equal(subtypes, []string{"success", "error_during_execution"}) {
		t.Fatalf("results = %v: the spared turn must succeed and the named one end interrupted", subtypes)
	}
}

// Claude: an interrupt answers control_response with the messages still
// queued in the CLI; the turn ends with error_during_execution, and a queued
// message survives the interrupt and runs as the next turn.
func TestClaudeProtocolInterruptKeepsQueuedMessages(t *testing.T) {
	rows := loadProtocol(t, "claude-interrupt-with-queued-message")
	var response map[string]any
	var results []protocolRow
	for _, row := range rows {
		switch row.str("type") {
		case "control_response":
			response, _ = row.fields["response"].(map[string]any)
		case "result":
			results = append(results, row)
		}
	}
	if response == nil || response["subtype"] != "success" {
		t.Fatalf("control_response = %v", response)
	}
	queued, _ := response["response"].(map[string]any)["still_queued"].([]any)
	if len(queued) != 1 {
		t.Fatalf("still_queued = %v", queued)
	}
	if len(results) != 2 || results[0].str("subtype") != "error_during_execution" || results[1].str("subtype") != "success" {
		t.Fatalf("results = %d", len(results))
	}
	if ids, _ := results[1].fields["user_message_uuids"].([]any); len(ids) != 1 || ids[0] != queued[0] {
		t.Fatalf("second turn uuids = %v, want the queued message %v", ids, queued[0])
	}
	interrupted := parseClaude(results[0].raw)
	if len(interrupted) != 1 || interrupted[0].kind != obsTurnCompleted || interrupted[0].failure == "" {
		t.Fatalf("interrupted result = %+v, want a failed turn completion", interrupted)
	}
}

// Claude: a background task outlives its turn and, when it finishes, the CLI
// starts a turn of its own with no stdin input. Idle must see both.
func TestClaudeProtocolBackgroundTaskStartsATurnOnItsOwn(t *testing.T) {
	rows := loadProtocol(t, "claude-background-task")
	firstResult, notification, secondResult := -1, -1, -1
	for index, row := range rows {
		switch {
		case !row.out():
		case row.str("type") == "result" && firstResult < 0:
			firstResult = index
		case row.str("type") == "system" && row.str("subtype") == "task_notification":
			notification = index
		case row.str("type") == "result":
			secondResult = index
		}
	}
	if !(firstResult >= 0 && firstResult < notification && notification < secondResult) {
		t.Fatalf("result=%d task_notification=%d second result=%d", firstResult, notification, secondResult)
	}
	var started bool
	inputs := 0
	for _, row := range rows {
		if row.str("subtype") == "task_started" && row.fields["is_backgrounded"] == true {
			started = true
		}
		if !row.out() {
			inputs++
		}
	}
	if !started || inputs != 1 {
		t.Fatalf("backgrounded task_started=%v, stdin rows=%d: the second turn must start with no input", started, inputs)
	}
	// The task list empties before that turn starts: an empty list alone is
	// not idle.
	emptied := slices.IndexFunc(rows, func(r protocolRow) bool {
		tasks, ok := r.fields["tasks"].([]any)
		return r.str("subtype") == "background_tasks_changed" && ok && len(tasks) == 0
	})
	init := -1
	for index := notification; index < len(rows); index++ {
		if rows[index].str("subtype") == "init" {
			init = index
			break
		}
	}
	if !(notification < emptied && emptied < init && init < secondResult) {
		t.Fatalf("notification=%d empty list=%d init=%d second result=%d", notification, emptied, init, secondResult)
	}
}

// Claude: "/compact" sent as user text runs the compaction and reports a
// compact_boundary with its own metadata before the replay of our message.
func TestClaudeProtocolCompactAsText(t *testing.T) {
	rows := loadProtocol(t, "claude-compact-as-text")
	boundary := slices.IndexFunc(rows, func(r protocolRow) bool { return r.str("subtype") == "compact_boundary" })
	if boundary < 0 {
		t.Fatal("no compact_boundary")
	}
	metadata, _ := rows[boundary].fields["compact_metadata"].(map[string]any)
	if metadata["trigger"] != "manual" || metadata["pre_tokens"] == nil {
		t.Fatalf("compact_metadata = %v", metadata)
	}
}

// Claude: --resume of a session the CLI does not have answers one result
// row naming that session, before any turn, and exits 1. V1 reads exactly
// that row as a failed resume; the same row for another session is not.
func TestClaudeProtocolResumeOfAnUnknownSession(t *testing.T) {
	rows := loadProtocol(t, "claude-resume-unknown-session")
	index := slices.IndexFunc(rows, func(r protocolRow) bool { return r.out() && r.str("type") == "result" })
	if index < 0 {
		t.Fatal("no result row")
	}
	row := rows[index]
	if observations := parseClaude(row.raw); len(observations) != 1 || observations[0].kind != obsResumeFailed {
		t.Fatalf("observations = %+v", observations)
	}
	other := strings.Replace(string(row.raw), `"session_id":"`+row.str("session_id"), `"session_id":"another-session`, 1)
	if observations := parseClaude([]byte(other)); len(observations) == 1 && observations[0].kind == obsResumeFailed {
		t.Fatal("a row for another session is a failed resume")
	}
}

// Claude: set_model answers with the resolved model; the next turn uses it.
func TestClaudeProtocolSetModel(t *testing.T) {
	rows := loadProtocol(t, "claude-set-model-control-request")
	var models []string
	for _, row := range rows {
		if row.str("type") == "system" && row.str("subtype") == "init" {
			models = append(models, row.str("model"))
		}
	}
	if len(models) != 2 || models[0] == models[1] {
		t.Fatalf("init models = %v, want the change visible on the next turn", models)
	}
}

// Claude: total_cost_usd of a result is the session's running total; the
// result's own cost is in model_usage_since_last_result. Each completed
// turn reports its own cost, never what earlier turns already reported.
func TestClaudeProtocolTurnCostIsTheResultsOwn(t *testing.T) {
	for _, fixture := range []string{"claude-background-task", "claude-now-mid-tool-human"} {
		t.Run(fixture, func(t *testing.T) {
			var costs []any
			var totals []float64
			for _, row := range loadProtocol(t, fixture) {
				if !row.out() || row.str("type") != "result" {
					continue
				}
				totals = append(totals, row.fields["total_cost_usd"].(float64))
				for _, o := range parseClaude(row.raw) {
					if o.kind == obsTurnCompleted {
						costs = append(costs, o.turn.Usage["cost_usd"])
					}
				}
			}
			if len(costs) != 2 || totals[1] <= totals[0] {
				t.Fatalf("results: costs %v, session totals %v", costs, totals)
			}
			first, second := costs[0].(float64), costs[1].(float64)
			if math.Abs(first-totals[0]) > 1e-12 || math.Abs(second-(totals[1]-totals[0])) > 1e-12 {
				t.Fatalf("turn costs %v, %v; want %v and %v (session totals %v)", first, second, totals[0], totals[1]-totals[0], totals)
			}
		})
	}
	// A result without per-model costs reports none.
	for _, o := range parseClaude([]byte(`{"type":"result","subtype":"success","total_cost_usd":0.5,"usage":{"input_tokens":3}}`)) {
		if _, reported := o.turn.Usage["cost_usd"]; o.kind == obsTurnCompleted && reported {
			t.Fatalf("cost from the session total: %v", o.turn.Usage)
		}
	}
}

// A result's own cost is the sum of its per-model costs; one model without
// its cost, or none reported, leaves it unknown (absent), which is not 0.
func TestClaudeResultCostTable(t *testing.T) {
	for name, test := range map[string]struct {
		models string
		want   *float64
	}{
		"two models":         {`{"claude-opus-5-5":{"costUSD":0.25},"claude-haiku-5-5":{"costUSD":0.5}}`, ptr(0.75)},
		"one model":          {`{"claude-opus-5-5":{"costUSD":0.25}}`, ptr(0.25)},
		"free":               {`{"claude-opus-5-5":{"costUSD":0}}`, ptr(0.0)},
		"a model without it": {`{"claude-opus-5-5":{"costUSD":0.25},"claude-haiku-5-5":{"inputTokens":3}}`, nil},
		"none":               {`{}`, nil},
		"absent":             {``, nil},
	} {
		t.Run(name, func(t *testing.T) {
			row := `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":9}`
			if test.models != "" {
				row = `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":9,"model_usage_since_last_result":` + test.models + `}`
			}
			var got any
			reported := false
			for _, o := range parseClaude([]byte(row)) {
				if o.kind == obsTurnCompleted {
					got, reported = o.turn.Usage["cost_usd"]
				}
			}
			switch {
			case test.want == nil && reported:
				t.Fatalf("cost %v, want unknown", got)
			case test.want != nil && (!reported || math.Abs(got.(float64)-*test.want) > 1e-12):
				t.Fatalf("cost %v (reported %v), want %v", got, reported, *test.want)
			}
		})
	}
}

func ptr[T any](value T) *T { return &value }

// claudeCompacts are the /compact messages a transcript wrote, in order.
func claudeCompacts(rows []protocolRow) []string {
	var ids []string
	for _, row := range rows {
		if !row.out() && row.str("type") == "user" && row.fields["priority"] == "next" && strings.Contains(string(row.raw), `"text":"/compact"`) {
			ids = append(ids, row.str("uuid"))
		}
	}
	return ids
}

// claudeCompaction is what the parser reads of the compaction of id: the
// index of the init naming it, of its result, and the manual compaction
// read between them (nil: none).
func claudeCompaction(t *testing.T, observations []observation, id string) (start, end int, compact *compactObservation) {
	t.Helper()
	start = slices.IndexFunc(observations, func(o observation) bool {
		return o.kind == obsTurnStarted && slices.Contains(o.turn.MessageIDs, id)
	})
	end = slices.IndexFunc(observations, func(o observation) bool {
		return o.kind == obsTurnCompleted && slices.Contains(o.turn.MessageIDs, id)
	})
	if start < 0 || end < start {
		t.Fatalf("compaction of %s: init %d, result %d", id, start, end)
	}
	if done := observations[end].turn; done.LocalCommand != "compact" || done.Status != "completed" || observations[end].failure != "" {
		t.Fatalf("compaction result = %+v (failure %q)", done, observations[end].failure)
	}
	for _, o := range observations[start:end] {
		if o.kind == obsCompact {
			if compact != nil {
				t.Fatal("two compactions in one /compact")
			}
			compact = o.compact
		}
	}
	return start, end, compact
}

// Claude: the compaction a "/compact" (user input, priority next) runs is
// the turn whose init and result name its message, and only its manual
// compact_boundary row between them shows that it compacted: a short
// history, a failed summary request and an interrupt end in the same
// success result of the compact command with no boundary, and only the
// result's text tells them apart (probes compact_*, 2.1.318).
func TestClaudeProtocolCompactionIsTheBoundaryInsideItsTurn(t *testing.T) {
	rows := loadProtocol(t, "claude-step3-compact-next-idle")
	observations := observeAll(rows, parseClaude, 0)
	_, _, compact := claudeCompaction(t, observations, claudeCompacts(rows)[0])
	if compact == nil || !compact.Stdout || compact.Trigger != "manual" || compact.Phase != compactCompleted || compact.OccurrenceID == "" ||
		compact.BeforeTokens == nil || compact.AfterTokens == nil {
		t.Fatalf("compaction = %+v", compact)
	}

	for name, want := range map[string]string{"claude-step3-compact-summary-fails": "Error during compaction:", "claude-step3-compact-interrupted": ""} {
		rows := loadProtocol(t, name)
		observations := observeAll(rows, parseClaude, 0)
		_, end, compact := claudeCompaction(t, observations, claudeCompacts(rows)[0])
		if compact != nil || !strings.HasPrefix(observations[end].turn.Result, want) || (want == "" && observations[end].turn.Result != "") {
			t.Fatalf("%s: compaction %+v, result %q", name, compact, observations[end].turn.Result)
		}
	}

	rows = loadProtocol(t, "claude-step3-compact-short-history")
	observations = observeAll(rows, parseClaude, 0)
	compacts := claudeCompacts(rows)
	if len(compacts) != 3 {
		t.Fatalf("compacts = %v", compacts)
	}
	for index, id := range compacts {
		_, end, compact := claudeCompaction(t, observations, id)
		if compacted := index == 1; (compact != nil) != compacted || (!compacted && observations[end].turn.Result != "Not enough messages to compact.") {
			t.Fatalf("compact %d: compaction %+v, result %q", index, compact, observations[end].turn.Result)
		}
	}
}

// Claude: a "/compact" written while a turn runs (a user turn mid-tool, or
// a turn the CLI started on its own) never enters that turn: it starts
// after the running turn's result, as a turn of its own.
func TestClaudeProtocolCompactionWaitsForTheRunningTurn(t *testing.T) {
	for _, name := range []string{"claude-step3-compact-behind-user-turn", "claude-step3-compact-behind-turn-of-its-own"} {
		rows := loadProtocol(t, name)
		observations := observeAll(rows, parseClaude, 0)
		id := claudeCompacts(rows)[0]
		written := slices.IndexFunc(rows, func(r protocolRow) bool { return !r.out() && r.str("uuid") == id })
		// The turn running when it was written: the last init before the write.
		var running string
		for _, row := range rows[:written] {
			if row.out() && row.str("subtype") == "init" {
				running = row.str("uuid")
			}
		}
		start, _, compact := claudeCompaction(t, observations, id)
		runningStart := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsTurnStarted && o.turnID == running })
		runningEnd := slices.IndexFunc(observations[runningStart+1:], func(o observation) bool { return o.kind == obsTurnCompleted })
		if runningStart < 0 || runningEnd < 0 || runningStart+1+runningEnd > start || compact == nil {
			t.Fatalf("%s: running turn %d..%d, compaction from %d (%+v)", name, runningStart, runningStart+1+runningEnd, start, compact)
		}
		if slices.Contains(observations[runningStart+1+runningEnd].turn.MessageIDs, id) {
			t.Fatalf("%s: the running turn's result names the /compact", name)
		}
	}
}

// The cancel of a running Claude turn: transcripts of
// tools/live-protocol-probe/claude-cancel.mjs, recorded on claude 2.1.325;
// the same scenarios hold on 2.1.311 and 2.1.318. Every interrupt is written
// as V1 writes it: it names the messages of the latest turn of the process
// that a message of V1's opened.

// cancelFacts is what the engine reads from a transcript, in order: turn
// starts by kind, turn ends by status, interrupt answers, and the starts of
// background tasks and the ends of tasks (the end of a foreground command
// is reported too; the engine drops the end of a task it did not see start
// in the background).
func cancelFacts(t *testing.T, name string) []string {
	t.Helper()
	var facts []string
	for _, o := range observeAll(loadProtocol(t, name), parseClaude, 0) {
		switch o.kind {
		case obsTurnStarted:
			facts = append(facts, "start:"+o.turn.Kind)
		case obsTurnCompleted:
			facts = append(facts, "end:"+o.turn.Status)
		case obsControl:
			facts = append(facts, "answer:"+o.control.RequestID+":"+o.control.Subtype+":"+o.control.Turn)
		case obsBackground:
			facts = append(facts, "task:"+o.background.Phase)
		}
	}
	return facts
}

// writtenInterrupts is what each interrupt of a transcript named.
func writtenInterrupts(t *testing.T, rows []protocolRow) [][]any {
	t.Helper()
	var names [][]any
	for _, row := range rows {
		if !row.out() && row.str("type") == "control_request" {
			request := row.fields["request"].(map[string]any)
			if request["subtype"] != "interrupt" || len(request) != 2 {
				t.Fatalf("the request %v is not the interrupt V1 writes", request)
			}
			names = append(names, request["for_user_message_uuids"].([]any))
		}
	}
	return names
}

// Claude: a turn the CLI started on its own (its init names no message) is
// stopped by an interrupt naming the message of the latest turn a message
// opened. A message the CLI holds queued survives and runs next; once that
// message's turn runs, the same names spare it.
func TestClaudeProtocolCancelStopsATurnOfItsOwnByTheLatestMessageTurn(t *testing.T) {
	rows := loadProtocol(t, "claude-cancel-cancel-turn-of-its-own")
	want := []string{"start:user", "task:started", "end:completed", "task:completed", "start:background",
		"answer:cancel-own:success:stopped", "end:interrupted", "start:user", "answer:late-own:success:spared", "task:completed", "end:completed"}
	if facts := cancelFacts(t, "claude-cancel-cancel-turn-of-its-own"); !slices.Equal(facts, want) {
		t.Fatalf("facts = %v, want %v", facts, want)
	}
	names := writtenInterrupts(t, rows)
	var first, queued string
	var stillQueued []any
	for _, row := range rows {
		switch {
		case !row.out() && row.str("type") == "user" && first == "":
			first = row.str("uuid")
		case !row.out() && row.str("type") == "user":
			queued = row.str("uuid")
		case row.str("type") == "control_response" && stillQueued == nil:
			stillQueued, _ = row.fields["response"].(map[string]any)["response"].(map[string]any)["still_queued"].([]any)
		}
	}
	if len(names) != 2 || len(names[0]) != 1 || names[0][0] != first || names[1][0] != first {
		t.Fatalf("the interrupts named %v, want the first turn's message %s", names, first)
	}
	if len(stillQueued) != 1 || stillQueued[0] != queued {
		t.Fatalf("still_queued = %v, want the queued message %s", stillQueued, queued)
	}
}

// Claude: an interrupt that comes after its target ended. With no turn
// running the answer is idle; a turn the CLI started on its own since is
// stopped; a later message's turn is spared and completes.
func TestClaudeProtocolLateInterrupt(t *testing.T) {
	want := []string{"start:user", "task:started", "end:completed", "answer:late-idle:success:idle", "task:completed", "start:background",
		"answer:late-descendant:success:stopped", "end:interrupted", "start:user", "answer:late-next:success:spared", "task:completed", "end:completed"}
	if facts := cancelFacts(t, "claude-cancel-late-interrupt"); !slices.Equal(facts, want) {
		t.Fatalf("facts = %v, want %v", facts, want)
	}
	names := writtenInterrupts(t, loadProtocol(t, "claude-cancel-late-interrupt"))
	if len(names) != 3 || names[0][0] != names[1][0] || names[1][0] != names[2][0] {
		t.Fatalf("the three interrupts must name the same message: %v", names)
	}
}

// Claude: a cancel stops the turn and leaves the background command the
// turn started: the command runs to its end (status completed) after the
// interrupted result, and the CLI then starts a turn of its own for it.
func TestClaudeProtocolCancelLeavesABackgroundCommandRunning(t *testing.T) {
	want := []string{"start:user", "task:started", "answer:cancel_with_background_command:success:stopped", "end:interrupted",
		"task:completed", "start:background", "end:completed"}
	if facts := cancelFacts(t, "claude-cancel-cancel-with-background-command"); !slices.Equal(facts, want) {
		t.Fatalf("facts = %v, want %v", facts, want)
	}
	for _, row := range loadProtocol(t, "claude-cancel-cancel-with-background-command") {
		if row.str("subtype") == "task_notification" && row.str("status") != "completed" {
			t.Fatalf("the background command ended %q, want completed", row.str("status"))
		}
	}
}

// Claude: a cancel ends the background subagents of the process, the one
// the canceled turn started and one an earlier turn started: each is
// reported stopped before the interrupt is answered.
func TestClaudeProtocolCancelEndsBackgroundSubagents(t *testing.T) {
	for name, want := range map[string][]string{
		"claude-cancel-cancel-with-background-agent": {"start:user", "task:started", "task:completed",
			"answer:cancel_with_background_agent:success:stopped", "end:interrupted"},
		"claude-cancel-cancel-ends-earlier-background-agent": {"start:user", "task:started", "end:completed", "start:user", "task:completed",
			"answer:cancel-later-turn:success:stopped", "end:interrupted"},
	} {
		if facts := cancelFacts(t, name); !slices.Equal(facts, want) {
			t.Fatalf("%s: facts = %v, want %v", name, facts, want)
		}
		rows := loadProtocol(t, name)
		agents, stopped := 0, 0
		for _, row := range rows {
			switch {
			case row.str("subtype") == "task_started" && row.str("task_type") == "local_agent" && row.fields["is_backgrounded"] == true:
				agents++
			case row.str("subtype") == "task_notification" && row.str("status") == "stopped":
				stopped++
			}
		}
		if names := writtenInterrupts(t, rows); agents != 1 || stopped != 1 || len(names) != 1 || len(names[0]) != 1 {
			t.Fatalf("%s: %d background subagents, %d stopped, interrupts %v", name, agents, stopped, names)
		}
	}
}
