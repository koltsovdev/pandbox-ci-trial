package conversation

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Codex app-server regression tests over live-protocol transcripts (see
// protocol_test.go).

// Codex: turn/steer answers {turnId} of the running turn and the steered
// input joins that turn: one turn/started for it.
func TestCodexProtocolSteerJoinsTheRunningTurn(t *testing.T) {
	rows := loadProtocol(t, "codex-steer-mid-turn")
	observations := observeAll(rows, parseCodex, 0)
	started := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsTurnStarted })
	if started < 0 {
		t.Fatal("no turn started")
	}
	turnID := observations[started].turnID
	var steer map[string]any
	for _, row := range rows {
		if result, ok := row.fields["result"].(map[string]any); ok && result["turnId"] != nil {
			steer = result
			break
		}
	}
	if steer == nil || steer["turnId"] != turnID {
		t.Fatalf("steer result = %v, want turnId %s", steer, turnID)
	}
	turnStarts := 0
	for _, o := range observations[:slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsTurnCompleted })] {
		if o.kind == obsTurnStarted {
			turnStarts++
		}
	}
	if turnStarts != 1 {
		t.Fatalf("turn starts before the first completion = %d", turnStarts)
	}
	// Refused steers: a wrong expected id and no active turn are -32600.
	var refusals []string
	for _, row := range rows {
		if failure, ok := row.fields["error"].(map[string]any); ok {
			refusals = append(refusals, failure["message"].(string))
		}
	}
	if len(refusals) != 2 || refusals[1] != "no active turn to steer" {
		t.Fatalf("refusals = %v", refusals)
	}
}

// Codex: turn/interrupt answers {} and the turn completes as interrupted. An
// interrupt naming a turn that already ended still interrupts the active
// turn, so V1 sends one only while its target is the active turn it saw.
// Each completion must reach the engine as the interrupted end of its turn.
func TestCodexProtocolInterruptAndTheStaleInterruptHazard(t *testing.T) {
	rows := loadProtocol(t, "codex-interrupt")
	var turns, statuses, interrupts []string
	for _, row := range rows {
		if !row.out() && row.str("method") == "turn/interrupt" {
			interrupts = append(interrupts, row.fields["params"].(map[string]any)["turnId"].(string))
		}
		if row.out() && row.str("method") == "turn/completed" {
			turn := row.fields["params"].(map[string]any)["turn"].(map[string]any)
			turns = append(turns, turn["id"].(string))
			statuses = append(statuses, turn["status"].(string))
		}
	}
	if len(turns) != 2 || turns[0] == turns[1] || !slices.Equal(interrupts, []string{turns[0], turns[0]}) {
		t.Fatalf("turns %v, interrupts %v: want two interrupts naming the first turn", turns, interrupts)
	}
	if !slices.Equal(statuses, []string{"interrupted", "interrupted"}) {
		t.Fatalf("turn statuses = %v: the stale interrupt no longer hits the active turn; revisit the cancel gate", statuses)
	}
	var completed []string
	for _, o := range observeAll(rows, parseCodex, 0) {
		if o.kind != obsTurnCompleted {
			continue
		}
		if o.turn == nil || o.turn.Status != "interrupted" || o.failure != "turn interrupted" {
			t.Fatalf("completion of %s: turn %+v, failure %q; want interrupted", o.turnID, o.turn, o.failure)
		}
		completed = append(completed, o.turnID)
	}
	if !slices.Equal(completed, turns) {
		t.Fatalf("parsed completions %v, want one per completed turn %v", completed, turns)
	}
}

// Codex: thread/compact/start answers {} and runs a compact turn; turn/start
// and turn/steer are refused while it runs (the latter with a structured
// activeTurnNotSteerable), and the compaction is a contextCompaction item.
func TestCodexProtocolCompactRefusesInputWhileItRuns(t *testing.T) {
	rows := loadProtocol(t, "codex-compact")
	var refusals []map[string]any
	compacted := false
	for _, row := range rows {
		if failure, ok := row.fields["error"].(map[string]any); ok {
			refusals = append(refusals, failure)
		}
		for _, o := range parseCodex(row.raw) {
			if o.kind == obsCompact {
				compacted = true
			}
		}
	}
	if !compacted || len(refusals) != 2 {
		t.Fatalf("compacted=%v refusals=%v", compacted, refusals)
	}
	data, _ := refusals[1]["data"].(map[string]any)
	info, _ := data["codexErrorInfo"].(map[string]any)
	if kind, _ := info["activeTurnNotSteerable"].(map[string]any); kind["turnKind"] != "compact" {
		t.Fatalf("steer refusal = %v", refusals[1])
	}
}

// Codex: the capacity failure is the exact message the execution retry
// policy recognizes, with codexErrorInfo serverOverloaded and willRetry
// false; usage and rate limits and a generic 503 are different signals.
func TestCodexProtocolCapacityFailureSignals(t *testing.T) {
	rows := loadProtocol(t, "codex-capacity-errors")
	infos := map[string]bool{}
	for _, row := range rows {
		if row.str("method") != "error" {
			continue
		}
		params := row.fields["params"].(map[string]any)
		if params["willRetry"] != false {
			t.Fatalf("final error with willRetry = %v", params["willRetry"])
		}
		failure := params["error"].(map[string]any)
		encoded, _ := json.Marshal(failure["codexErrorInfo"])
		infos[string(encoded)] = true
		if failure["codexErrorInfo"] == "serverOverloaded" && failure["message"] != "Selected model is at capacity. Please try a different model." {
			t.Fatalf("capacity message = %q", failure["message"])
		}
	}
	for _, want := range []string{`"serverOverloaded"`, `"rateLimitExceeded"`, `"usageLimitExceeded"`, `{"responseTooManyFailedAttempts":{"httpStatusCode":429}}`, `{"httpConnectionFailed":{"httpStatusCode":503}}`} {
		if !infos[want] {
			t.Fatalf("codexErrorInfo %s missing from %v", want, infos)
		}
	}
}

// Codex: a background command outlives its turn: its item completes after
// turn/completed, and thread/backgroundTerminals/list names it meanwhile.
func TestCodexProtocolBackgroundTerminalOutlivesTheTurn(t *testing.T) {
	rows := loadProtocol(t, "codex-background-terminal")
	completed := slices.IndexFunc(rows, func(r protocolRow) bool { return r.str("method") == "turn/completed" })
	command := slices.IndexFunc(rows, func(r protocolRow) bool {
		if r.str("method") != "item/completed" {
			return false
		}
		item, _ := r.fields["params"].(map[string]any)["item"].(map[string]any)
		return item["type"] == "commandExecution"
	})
	if completed < 0 || command < completed {
		t.Fatalf("turn completed at %d, command completed at %d", completed, command)
	}
	listed := false
	for _, row := range rows {
		if result, ok := row.fields["result"].(map[string]any); ok {
			if data, ok := result["data"].([]any); ok && len(data) == 1 {
				listed = data[0].(map[string]any)["processId"] != nil
			}
		}
	}
	if !listed {
		t.Fatal("the background terminal was not listed while running")
	}
}

// Codex: image input is accepted on turn/start (a data URL, msg-a) and on
// turn/steer into the running turn (a local file, msg-c), and each message is
// echoed as the userMessage of the turn it joined, with its image. The echo
// is the CLI's record of its input, not proof that the provider got the
// bytes: msg-d names a missing file and is echoed the same way, though it
// reaches the provider as a text note. Byte delivery is asserted by the
// probe's `images` scenario against the captured provider requests.
func TestCodexProtocolImageInputIsEchoedPerMessage(t *testing.T) {
	rows := loadProtocol(t, "codex-images")
	requests := map[float64]string{} // RPC id → client message id
	turnOf := map[string]string{}    // client message id → turn the answer names
	echoed := map[string][]string{}  // client message id → its userMessage content types
	echoTurn := map[string]string{}
	for _, row := range rows {
		method := row.str("method")
		if !row.out() && (method == "turn/start" || method == "turn/steer") {
			requests[row.fields["id"].(float64)] = row.fields["params"].(map[string]any)["clientUserMessageId"].(string)
		}
		if result, ok := row.fields["result"].(map[string]any); ok && row.out() {
			if message, ok := requests[row.fields["id"].(float64)]; ok {
				turnOf[message] = codexResultTurn(result)
			}
		}
		if method != "item/started" {
			continue
		}
		params := row.fields["params"].(map[string]any)
		item := params["item"].(map[string]any)
		if item["type"] != "userMessage" {
			continue
		}
		client, _ := item["clientId"].(string)
		echoTurn[client], _ = params["turnId"].(string)
		for _, content := range item["content"].([]any) {
			echoed[client] = append(echoed[client], content.(map[string]any)["type"].(string))
		}
	}
	for message, image := range map[string]string{"msg-a": "image", "msg-c": "localImage", "msg-d": "localImage"} {
		if turnOf[message] == "" || echoTurn[message] != turnOf[message] {
			t.Fatalf("%s: answered for turn %q, echoed in turn %q", message, turnOf[message], echoTurn[message])
		}
		if !slices.Equal(echoed[message], []string{image, "text"}) {
			t.Fatalf("%s echoed as %v, want [%s text]", message, echoed[message], image)
		}
	}
	if turnOf["msg-c"] != turnOf["msg-b"] {
		t.Fatalf("the steered image joined turn %q, not the running turn %q", turnOf["msg-c"], turnOf["msg-b"])
	}
}

// codexResultTurn is the turn a turn/start ({turn: {id}}) or turn/steer
// ({turnId}) answer names.
func codexResultTurn(result map[string]any) string {
	if id, ok := result["turnId"].(string); ok {
		return id
	}
	turn, _ := result["turn"].(map[string]any)
	id, _ := turn["id"].(string)
	return id
}

// Codex: thread/resume continues a thread created by `codex exec` under the
// same id; an unknown id is refused, never replaced by a new thread. Asked
// as V1 asks (excludeTurns), the answer carries no turns; the probe checked
// that the history still reaches the provider.
func TestCodexProtocolResumeKeepsTheExecThread(t *testing.T) {
	rows := loadProtocol(t, "codex-resume-exec-thread")
	requested := map[float64]string{}
	var resumed, refused []string
	for _, row := range rows {
		if !row.out() && row.str("method") == "thread/resume" {
			params := row.fields["params"].(map[string]any)
			requested[row.fields["process"].(float64)] = params["threadId"].(string)
			if params["excludeTurns"] != true {
				t.Fatalf("a resume not asked as V1 asks: %s", row.raw)
			}
		}
		if row.out() && row.str("method") == "thread/started" {
			t.Fatalf("a resume started a new thread: %s", row.raw)
		}
		if result, ok := row.fields["result"].(map[string]any); ok && row.out() {
			if thread, ok := result["thread"].(map[string]any); ok {
				resumed = append(resumed, thread["id"].(string))
				if turns, _ := thread["turns"].([]any); len(turns) != 0 {
					t.Fatalf("the resume answer carries %d turns", len(turns))
				}
			}
		}
		if failure, ok := row.fields["error"].(map[string]any); ok {
			refused = append(refused, failure["message"].(string))
		}
	}
	if len(resumed) != 1 || resumed[0] != requested[1] {
		t.Fatalf("resumed %v, requested %v", resumed, requested)
	}
	if len(refused) != 1 || !strings.HasPrefix(refused[0], "no rollout found for thread id") {
		t.Fatalf("refusals = %v", refused)
	}
}

// protocolRefusals are the JSON-RPC error answers of a transcript with the
// request each answers.
func protocolRefusals(t *testing.T, name string) (refusals []*rpcError, requests []map[string]any) {
	t.Helper()
	rows := loadProtocol(t, name)
	byID := map[float64]map[string]any{}
	for _, row := range rows {
		if !row.out() && row.str("method") != "" {
			if id, ok := row.fields["id"].(float64); ok {
				byID[id] = row.fields
			}
		}
		if _, ok := row.fields["error"]; ok && row.out() {
			var message struct {
				Error *rpcError `json:"error"`
			}
			if err := json.Unmarshal(row.raw, &message); err != nil || message.Error == nil {
				t.Fatalf("refusal row %s: %v", row.raw, err)
			}
			refusals = append(refusals, message.Error)
			requests = append(requests, byID[row.fields["id"].(float64)])
		}
	}
	return refusals, requests
}

// The refusal classifiers read the real app-server's refusals exactly, and
// nothing that only resembles them: a refusal they do not recognize fails
// the message instead of sending it again.
func TestCodexProtocolRefusalsAreClassifiedExactly(t *testing.T) {
	steers, steerRequests := protocolRefusals(t, "codex-steer-mid-turn")
	compacts, compactRequests := protocolRefusals(t, "codex-compact")
	if len(steers) != 2 || len(compacts) != 2 {
		t.Fatalf("refusals: %d steer, %d compact", len(steers), len(compacts))
	}
	mismatch, noActive := steers[0], steers[1]
	expected := steerRequests[0]["params"].(map[string]any)["expectedTurnId"].(string)
	if active, ok := activeTurnMismatch(mismatch, expected); !ok || active != "01a1bdb8-ff61-73a3-9c63-d080ce5f6f8c" {
		t.Fatalf("mismatch %q (expected %s) = %q, %v", mismatch.Message, expected, active, ok)
	}
	if _, ok := activeTurnMismatch(mismatch, "another-turn"); ok {
		t.Fatal("a mismatch naming another expected turn than the one sent was taken")
	}
	if !noActiveTurn(noActive) || noActiveTurn(mismatch) || noActiveTurn(&rpcError{Code: codexInternalError, Message: noActive.Message}) {
		t.Fatalf("no active turn: %+v", noActive)
	}
	start, steer := compacts[0], compacts[1]
	if compactRequests[0]["method"] != "turn/start" || compactRequests[1]["method"] != "turn/steer" {
		t.Fatalf("compact refusals answer %v, %v", compactRequests[0]["method"], compactRequests[1]["method"])
	}
	if notSteerable("turn/start", start) != "compact" || notSteerable("turn/steer", steer) != "compact" {
		t.Fatalf("not steerable: start %q, steer %q", notSteerable("turn/start", start), notSteerable("turn/steer", steer))
	}
	// Each form only for its own method and code.
	if notSteerable("turn/steer", start) != "" || notSteerable("turn/start", steer) != "" {
		t.Fatal("a not-steerable form was read for the other method")
	}
	for name, refusal := range map[string]*rpcError{
		"mismatch text, other code":      {Code: codexInternalError, Message: mismatch.Message},
		"mismatch with extra text":       {Code: codexInvalidRequest, Message: mismatch.Message + " (retry)"},
		"mismatch without the backticks": {Code: codexInvalidRequest, Message: "expected active turn id " + expected + " but found other"},
	} {
		if _, ok := activeTurnMismatch(refusal, expected); ok {
			t.Errorf("%s was read as a mismatch", name)
		}
	}
	for name, refusal := range map[string]*rpcError{
		"start text, other code": {Code: codexInvalidRequest, Message: start.Message},
		"named in another error": {Code: codexInternalError, Message: "model unavailable; not an ActiveTurnNotSteerable { turn_kind: Compact } case"},
		"structure, other code":  {Code: codexInternalError, Message: steer.Message, Data: steer.Data},
		"structure without kind": {Code: codexInvalidRequest, Message: steer.Message, Data: json.RawMessage(`{"codexErrorInfo":{"activeTurnNotSteerable":{}}}`)},
	} {
		if kind := notSteerable("turn/start", refusal) + notSteerable("turn/steer", refusal); kind != "" {
			t.Errorf("%s was read as not steerable (%q)", name, kind)
		}
	}
}

// codexCompaction collects what the parser reads of turnID's compaction:
// its item's start and completion, and the turn's end.
type codexCompaction struct {
	started, completed *compactObservation
	end                *observation
}

func codexCompactions(observations []observation) map[string]*codexCompaction {
	turns := map[string]*codexCompaction{}
	of := func(turn string) *codexCompaction {
		if turns[turn] == nil {
			turns[turn] = &codexCompaction{}
		}
		return turns[turn]
	}
	for index, o := range observations {
		switch {
		case o.kind == obsCompact && o.compact.Phase == compactStarted:
			of(o.compact.TurnID).started = o.compact
		case o.kind == obsCompact:
			of(o.compact.TurnID).completed = o.compact
		case o.kind == obsTurnCompleted && turns[o.turnID] != nil:
			turns[o.turnID].end = &observations[index]
		}
	}
	return turns
}

// Codex: thread/compact/start runs a turn whose contextCompaction item
// names that turn, with its times; a provider failure starts the item and
// never completes it, and the turn fails with the error; a turn/interrupt
// or a second compact ends the turn interrupted without a completed item
// (probes compact_*, 0.166.0; re-recorded on 0.167.0).
func TestCodexProtocolCompactionIsTheItemOfItsTurn(t *testing.T) {
	compactions := codexCompactions(observeAll(loadProtocol(t, "codex-step3-compact-order"), parseCodex, 0))
	if len(compactions) != 3 {
		t.Fatalf("compactions = %d", len(compactions))
	}
	for turn, c := range compactions {
		if c.started == nil || c.completed == nil || c.end == nil || c.end.turn.Status != "completed" || c.completed.OccurrenceID != c.started.OccurrenceID ||
			c.completed.StartedAt == nil || c.completed.CompletedAt == nil || c.completed.CompletedAt.Before(*c.completed.StartedAt) {
			t.Fatalf("compaction of %s = %+v", turn, c)
		}
	}

	failures := codexCompactions(observeAll(loadProtocol(t, "codex-step3-compact-provider-failure"), parseCodex, 0))
	if len(failures) != 2 {
		t.Fatalf("failed compactions = %d", len(failures))
	}
	for turn, c := range failures {
		if c.started == nil || c.completed != nil || c.end == nil || c.end.turn.Status != "failed" || c.end.failure == "" {
			t.Fatalf("failed compaction of %s = %+v", turn, c)
		}
	}

	for _, name := range []string{"codex-step3-compact-interrupted", "codex-step3-compact-twice"} {
		observations := observeAll(loadProtocol(t, name), parseCodex, 0)
		interrupted := 0
		for _, o := range observations {
			if o.kind == obsTurnCompleted && o.turn.Status == "interrupted" {
				interrupted++
				for _, c := range observations {
					if c.kind == obsCompact && c.compact.Phase == compactCompleted && c.compact.TurnID == o.turnID {
						t.Fatalf("%s: an interrupted turn completed its compaction", name)
					}
				}
			}
		}
		if interrupted != 1 {
			t.Fatalf("%s: interrupted turns = %d", name, interrupted)
		}
	}
}

// Codex: a compact written while a turn runs is answered {} and interrupts
// that turn; its compaction runs in a turn of its own after it. V1 writes a
// compact only when no turn may run.
func TestCodexProtocolCompactInterruptsTheRunningTurn(t *testing.T) {
	rows := loadProtocol(t, "codex-step3-compact-during-turn")
	compact := slices.IndexFunc(rows, func(r protocolRow) bool { return !r.out() && r.str("method") == "thread/compact/start" })
	if compact < 0 {
		t.Fatal("no compact")
	}
	var running string
	for _, row := range rows[:compact] {
		if row.str("method") == "turn/started" {
			running = row.fields["params"].(map[string]any)["turn"].(map[string]any)["id"].(string)
		}
	}
	observations := observeAll(rows[compact:], parseCodex, 0)
	ended := slices.IndexFunc(observations, func(o observation) bool { return o.kind == obsTurnCompleted && o.turnID == running })
	compacted := slices.IndexFunc(observations, func(o observation) bool {
		return o.kind == obsCompact && o.compact.Phase == compactCompleted && o.compact.TurnID != running
	})
	if ended < 0 || observations[ended].turn.Status != "interrupted" || compacted < ended {
		t.Fatalf("running turn end %d, compaction %d", ended, compacted)
	}
}
