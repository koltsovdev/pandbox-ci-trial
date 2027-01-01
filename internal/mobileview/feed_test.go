package mobileview

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The feed examples are the wire draft of the conversation feed: the app
// builds its types and merge rules on them before the server's builder
// exists. One conversation runs through most of them: the tail, an older
// page reaching the floor, the changes after the tail (a message delivered,
// a plan's later snapshot and open tools completed or ended at the same id
// and origin_seq with a larger rev), an empty change whose cursor moved, a
// change cut by its budget, a reset below the floor, and every kind and
// state alone. An empty tail still continues to changes; an older page
// whose events all belong to elements that began before it (results,
// delivery states, later plan snapshots) shows nothing and still moves
// before on. A second, short one is an older page and a later change of
// the same message, for a client's test that the order of answers does not
// matter.
func TestFeedExamplesMatchTheContract(t *testing.T) {
	for name, value := range map[string]any{
		"feed_tail.json":            exampleFeedTail(),
		"feed_older.json":           exampleFeedOlder(),
		"feed_changes.json":         exampleFeedChanges(),
		"feed_changes_empty.json":   FeedChanges{Schema: FeedSchema, Floor: 3800, Through: 4350, Items: []FeedItem{}, Liveness: []FeedLivenessUpdate{}, Next: feedCursor("changes", 4350)},
		"feed_changes_more.json":    exampleFeedChangesMore(),
		"feed_reset.json":           FeedReset{Schema: FeedSchema, Floor: 4500, Reset: FeedGap{ReasonCode: FeedResetBelowFloor}},
		"feed_reorder_older.json":   exampleReorderOlder(),
		"feed_reorder_changes.json": exampleReorderChanges(),
		"feed_items.json":           exampleFeedItems(),
		"feed_tail_empty.json": FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4500, Range: FeedRange{FromSeq: 4501, ThroughSeq: 4500}, Items: []FeedItem{},
			Changes: feedCursor("changes", 4500)},
		"feed_older_nothing_shown.json": FeedPage{Schema: FeedSchema, Floor: 1200, Through: 4310, Range: FeedRange{FromSeq: 3201, ThroughSeq: 3800},
			Items: []FeedItem{}, Before: feedCursor("before", 3201)},
	} {
		Golden(t, "testdata", name, value)
		if page, ok := value.(FeedPage); ok && (page.Changes == "") == strings.Contains(name, "tail") {
			t.Errorf("%s: a tail always continues to changes, an older page never does (changes %q)", name, page.Changes)
		}
	}
}

// One journal, two opening times. The first client sees updates in place.
// The second reads the answer before the page that owns the question.
func TestFeedQuestionExamples(t *testing.T) {
	const question = "Keep the CSV export?"
	const merge = "!4 Add the export button"
	asked := primary(FeedItem{
		ID: "q:6", OriginSeq: 4502, Rev: 4502, At: at(20, 2), UpdatedAt: at(20, 2),
		Kind: FeedQuestion, State: "asked", Visibility: show(FeedShowPrimary),
		Data:         FeedQuestionData{Number: 6, CardKind: FeedCardQuestion, Text: question},
		FallbackText: "Question #6 asked",
	}, "turn-19")
	open := peer(FeedItem{
		ID: "q:7", OriginSeq: 4510, Rev: 4515, At: at(20, 10), UpdatedAt: at(20, 15),
		Kind: FeedQuestion, State: "open", Visibility: show(FeedShowPeer),
		Data:         FeedQuestionData{Number: 7, CardKind: FeedCardMergeRequest, Text: merge, URL: "https://example.invalid/4"},
		FallbackText: "Merge request #7 open for review",
	}, "turn-6")
	tail := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4515, Range: FeedRange{FromSeq: 4501, ThroughSeq: 4515},
		Items: []FeedItem{asked, open}, Changes: feedCursor("changes", 4515)}
	Golden(t, "testdata", "feed_questions.json", tail)

	answered := asked
	answered.Rev, answered.UpdatedAt, answered.State = 4521, at(20, 21), "answered"
	answered.Data = FeedQuestionData{Number: 6, CardKind: FeedCardQuestion, Text: question, Choice: 1, ChoiceLabel: "yes", Answer: "Keep CSV."}
	answered.FallbackText = "Question #6 answered"
	merged := open
	merged.Rev, merged.UpdatedAt, merged.State = 4534, at(20, 34), "merged"
	merged.FallbackText = "Merge request #7 merged"
	input := func(seq uint64, number int64, text, source, fallback string) FeedItem {
		when := at(20, int(seq-4500))
		message := FeedMessageData{ID: fmt.Sprintf("msg-%d", seq), To: "primary", State: "accepted", Delivery: "steer",
			Revision: 1, Text: text, Attachments: []Attachment{}, AcceptedAt: when, QuestionNumber: number}
		return FeedItem{ID: "m:" + message.ID, OriginSeq: seq, Rev: seq, Kind: FeedUserMessage,
			At: when, UpdatedAt: when, State: message.State, Visibility: show(source), Data: message, FallbackText: fallback}
	}
	reply := input(4522, 6, "Answer from the Questions page:\n#6 Keep the CSV export? → yes. Keep CSV.", FeedShowInput, "Your response to card #6")
	report := input(4535, 7, "Update from Pandbox, not from the user:\n#7 MR !4 → merged into main on GitLab.\nThe result of the pipeline of main arrives later. Do not poll.", FeedShowSystem, "Pandbox update for merge request #7")
	changes := FeedChanges{Schema: FeedSchema, Floor: 4500, Through: 4540, Items: []FeedItem{answered, merged, reply, report},
		Liveness: []FeedLivenessUpdate{}, Next: feedCursor("changes", 4540)}
	Golden(t, "testdata", "feed_questions_changes.json", changes)
	newer := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4540, Range: FeedRange{FromSeq: 4520, ThroughSeq: 4540},
		Items: []FeedItem{reply, report}, Before: feedCursor("before", 4520), Changes: changes.Next}
	older := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4540, Range: FeedRange{FromSeq: 4501, ThroughSeq: 4519},
		Items: []FeedItem{answered, merged}}
	Golden(t, "testdata", "feed_questions_tail.json", newer)
	Golden(t, "testdata", "feed_questions_before.json", older)

	// Jump to question 6. The next page closes the gap to the newer tail.
	around := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4540, Range: FeedRange{FromSeq: 4501, ThroughSeq: 4509},
		Items: []FeedItem{answered}, After: feedCursor("after", 4509)}
	bridge := FeedPage{Schema: FeedSchema, Floor: 4500, Through: 4540, Range: FeedRange{FromSeq: 4510, ThroughSeq: 4519},
		Items: []FeedItem{merged}, Before: feedCursor("before", 4510), After: feedCursor("after", 4519)}
	Golden(t, "testdata", "feed_questions_around.json", around)
	Golden(t, "testdata", "feed_questions_after.json", bridge)

	for name, pages := range map[string][]FeedPage{"before": {newer, older}, "around": {newer, around, bridge}} {
		client := &feedClient{items: map[string]FeedItem{}}
		for _, page := range pages {
			client.page(page)
		}
		live := &feedClient{items: map[string]FeedItem{}}
		live.page(tail)
		live.changes(changes)
		if len(client.items) != 4 || !reflect.DeepEqual(client.items, live.items) {
			t.Errorf("%s and live changes disagree on the four rows", name)
		}
	}
}

func TestFeedToolDetailExamples(t *testing.T) {
	data := goTest(FeedToolCompleted)
	shortened := false
	detail := FeedToolDetail{Schema: FeedSchema, ID: "t:4240", OriginSeq: 4240, Rev: 4241,
		Input: &data.InputPreview, Output: &data.OutputPreview, OutputShortenedInStorage: &shortened}
	Golden(t, "testdata", "feed_tool_detail.json", detail)

	// Deliberately small chunks illustrate a split inside the input.
	first, last, empty := "café ", "☕", ""
	part := FeedToolDetail{Schema: FeedSchema, ID: "t:4580", OriginSeq: 4580, Rev: 4590,
		Input: &first, Next: feedCursor("tool", 4580)}
	Golden(t, "testdata", "feed_tool_detail_more.json", part)
	part.Input, part.Output, part.Next = &last, &empty, ""
	part.OutputShortenedInStorage = &shortened
	Golden(t, "testdata", "feed_tool_detail_last.json", part)
	shortened = true
	part.ID, part.OriginSeq, part.Rev = "e:4591", 4591, 4591
	part.Input, part.Output, part.InputRecovered = &data.InputPreview, &first, true
	Golden(t, "testdata", "feed_tool_detail_shortened.json", part)
	part.OutputShortenedInStorage, part.ID, part.OriginSeq, part.Rev = nil, "e:80", 80, 80
	Golden(t, "testdata", "feed_tool_detail_legacy.json", part)
}

func TestFeedErrorExamples(t *testing.T) {
	for code, message := range map[string]string{
		"tool_detail_stale": "The tool is still open or has changed. Reload its details after the feed updates.",
		"not_found":         "Not found",
		"feed_unavailable":  "The conversation feed is temporarily unavailable.",
		"invalid_cursor":    "Invalid feed cursor",
		"invalid_request":   "Invalid feed request",
	} {
		Golden(t, "testdata", "feed_error_"+code+".json", map[string]any{"error": map[string]string{"code": code, "message": message}})
	}
}

// feedCursor is an example of an opaque cursor: a client stores and sends
// it back, never reads it.
func feedCursor(kind string, seq uint64) string {
	return "f1." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "p1|%s|%d", kind, seq))
}

func at(minute, second int) time.Time {
	return time.Date(2026, 12, 2, 12, minute, second, 0, time.UTC)
}

func atRef(minute, second int) *time.Time {
	value := at(minute, second)
	return &value
}

func intRef(value int) *int       { return &value }
func int64Ref(value int64) *int64 { return &value }

func show(categories ...string) FeedVisibility { return FeedVisibility{AllOf: categories} }

func primary(item FeedItem, turn string) FeedItem {
	item.Role, item.Agent, item.Generation, item.TurnID = "primary", "claude", 1, turn
	return item
}

func peer(item FeedItem, turn string) FeedItem {
	item.Role, item.Agent, item.Generation, item.TurnID = "peer", "codex", 2, turn
	return item
}

// userMessage is the user's message msg-4201 in each delivery state, with
// what the journal proves: sending sets sent_at, delivered delivered_at and
// the turn; a message sent again is accepted with neither.
func userMessage(state, reason string, rev uint64, updated time.Time) FeedItem {
	message := FeedMessageData{ID: "msg-4201", To: "primary", State: state, StateReason: reason, Delivery: "steer", Revision: 1,
		Text: "Run the tests and fix what fails", Attachments: []Attachment{FromAttachment("failing.log")}, AcceptedAt: at(10, 0)}
	switch state {
	case "sending", "unknown":
		message.SentAt = atRef(10, 1)
	case "delivered":
		message.SentAt, message.DeliveredAt, message.TurnID = atRef(10, 1), atRef(10, 2), "turn-17"
	}
	return FeedItem{ID: "m:msg-4201", OriginSeq: 4201, Rev: rev, Kind: FeedUserMessage, At: at(10, 0), UpdatedAt: updated,
		Visibility: show(FeedShowInput), State: state, Data: message, FallbackText: "Your message"}
}

// agentMessage: a message between the agents has no delivery mode.
func agentMessage(state string, rev uint64, updated time.Time) FeedItem {
	message := FeedMessageData{ID: "msg-4290", To: "peer", From: "primary", State: state, Revision: 1,
		Text: "Please review the fix in internal/app/build.go", Attachments: []Attachment{}, AcceptedAt: at(14, 0)}
	if state == "delivered" {
		message.SentAt, message.DeliveredAt, message.TurnID = atRef(14, 1), atRef(14, 3), "turn-5"
	}
	return primary(FeedItem{ID: "m:msg-4290", OriginSeq: 4290, Rev: rev, Kind: FeedAgentMessage, At: at(14, 0), UpdatedAt: updated,
		Visibility: show(FeedShowPeers), State: state, Data: message, FallbackText: "Message between the agents"}, "turn-17")
}

func tool(id string, origin uint64, state string, rev uint64, updated time.Time, data FeedToolData) FeedItem {
	return primary(FeedItem{ID: id, OriginSeq: origin, Rev: rev, Kind: FeedTool, At: *data.StartedAt, UpdatedAt: updated,
		Visibility: show(FeedShowPrimary, FeedShowTools), State: state, Data: data, FallbackText: "Tool call"}, "turn-17")
}

func live(state string, through uint64) *FeedLiveness {
	return &FeedLiveness{State: state, CheckedThrough: through}
}

func goTest(state string) FeedToolData {
	data := FeedToolData{Name: "Bash", Summary: "go test ./...", InputPreview: `{"command":"go test ./..."}`, StartedAt: atRef(11, 0)}
	switch state {
	case FeedToolCompleted:
		data.OutputPreview, data.ExitCode, data.DurationMS, data.CompletedAt = "ok  \texample.com/app\t1.204s", intRef(0), int64Ref(1204), atRef(11, 1)
	case FeedToolFailed:
		data.OutputPreview, data.IsError, data.ExitCode, data.DurationMS, data.CompletedAt = "--- FAIL: TestBuild (0.01s)\n    build_test.go:14: want 2, got 3",
			true, intRef(1), int64Ref(980), atRef(11, 1)
	}
	return data
}

func raceTests() FeedToolData {
	return FeedToolData{Name: "Bash", Summary: "go test -race ./...", Description: "Run the tests with the race detector", InputPreview: `{"command":"go test -race ./..."}`, StartedAt: atRef(13, 0)}
}

func readBuild() FeedToolData {
	return FeedToolData{Name: "Read", Summary: "internal/app/build.go", InputPreview: `{"file_path":"internal/app/build.go"}`, StartedAt: atRef(13, 0)}
}

func plan(rev uint64, updated time.Time, steps ...FeedPlanStep) FeedItem {
	if steps == nil {
		steps = []FeedPlanStep{}
	}
	return primary(FeedItem{ID: "p:4231", OriginSeq: 4231, Rev: rev, Kind: FeedPlan, At: at(10, 2), UpdatedAt: updated, Visibility: show(FeedShowPrimary),
		Data: FeedPlanData{PlanKey: FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-17"}, Items: steps}, FallbackText: "Plan"}, "turn-17")
}

func text(id string, seq uint64, when time.Time, kind, body string) FeedItem {
	fallback := "Agent reply"
	if kind == FeedThinking {
		fallback = "Thinking"
	}
	return primary(FeedItem{ID: id, OriginSeq: seq, Rev: seq, Kind: kind, At: when, UpdatedAt: when, Visibility: show(FeedShowPrimary),
		Data: FeedTextData{Text: body}, FallbackText: fallback}, "turn-17")
}

func fileExport() FeedItem {
	return primary(FeedItem{ID: "e:4280", OriginSeq: 4280, Rev: 4280, Kind: FeedFileExport, At: at(13, 30), UpdatedAt: at(13, 30),
		Visibility: show(FeedShowPrimary), Data: FeedFileExportData{Name: "race-report.png", Size: 18432, Width: 800, Height: 600}, FallbackText: "Exported file"}, "turn-17")
}

func peerTool() FeedItem {
	data := FeedToolData{Name: "shell", Summary: "git diff --stat", InputPreview: `{"command":["git","diff","--stat"]}`, OutputPreview: " internal/app/build.go | 4 ++--",
		ExitCode: intRef(0), DurationMS: int64Ref(85), StartedAt: atRef(15, 20), CompletedAt: atRef(15, 20)}
	return peer(FeedItem{ID: "t:4302", OriginSeq: 4302, Rev: 4304, Kind: FeedTool, At: at(15, 20), UpdatedAt: at(15, 20),
		Visibility: show(FeedShowPeer, FeedShowTools), State: FeedToolCompleted, Data: data, FallbackText: "Tool call"}, "turn-5")
}

// peerRead is a long command, whose file the row would otherwise cut off.
func peerRead() FeedItem {
	const command = `/opt/pandbox/runtime/bin/bash -lc "sed -n '1,200p' internal/app/build.go"`
	return peer(FeedItem{ID: "t:4306", OriginSeq: 4306, Rev: 4307, Kind: FeedTool, At: at(15, 30), UpdatedAt: at(15, 30),
		Visibility: show(FeedShowPeer, FeedShowTools), State: FeedToolCompleted, Data: FeedToolData{Name: "shell", Summary: command,
			Action: &FeedToolAction{Kind: FeedActionRead, Name: "build.go"}, InputPreview: command, OutputPreview: "package app\n",
			ExitCode: intRef(0), DurationMS: int64Ref(12), StartedAt: atRef(15, 30), CompletedAt: atRef(15, 30)}, FallbackText: "Tool call"}, "turn-5")
}

func turnOutcome(id string, seq uint64, started, completed time.Time, ms int64) FeedItem {
	return primary(FeedItem{ID: id, OriginSeq: seq, Rev: seq, Kind: FeedTurnOutcome, At: completed, UpdatedAt: completed,
		Visibility: show(FeedShowPrimary), State: "completed", Data: FeedTurnOutcomeData{Status: "completed", DurationMS: int64Ref(ms),
			StartedAt: &started, CompletedAt: &completed, Model: "claude-opus-5-5", Effort: "high"}, FallbackText: "Turn done"}, "turn-17")
}

func exampleFeedTail() FeedPage {
	running := tool("t:4270", 4270, FeedToolOpen, 4270, at(13, 0), raceTests())
	running.Liveness = live(FeedLiveRunning, 4310)
	// Both open tools of the primary share its process's state.
	reading := tool("t:4275", 4275, FeedToolOpen, 4275, at(13, 0), readBuild())
	reading.Liveness = live(FeedLiveRunning, 4310)
	failed := goTest(FeedToolFailed)
	return FeedPage{Schema: FeedSchema, Floor: 3800, Through: 4310, Range: FeedRange{FromSeq: 4201, ThroughSeq: 4310}, Items: []FeedItem{
		userMessage("delivered", "", 4230, at(10, 2)),
		plan(4260, at(12, 0), FeedPlanStep{Text: "Reproduce the failure", Status: "completed"},
			FeedPlanStep{Text: "Fix the build step", Status: "in_progress"}, FeedPlanStep{Text: "Run the race tests", Status: "pending"}),
		text("e:4232", 4232, at(10, 3), FeedThinking, "The log points at the build step; run the tests first."),
		text("e:4235", 4235, at(10, 4), FeedAgentText, "Running the tests first."),
		tool("t:4240", 4240, FeedToolCompleted, 4241, at(11, 1), goTest(FeedToolCompleted)),
		tool("t:4251", 4251, FeedToolFailed, 4252, at(11, 1), failed),
		running,
		reading,
		fileExport(),
		agentMessage("accepted", 4290, at(14, 0)),
		peer(FeedItem{ID: "e:4300", OriginSeq: 4300, Rev: 4300, Kind: FeedNotice, At: at(15, 0), UpdatedAt: at(15, 0),
			Visibility: show(FeedShowSystem), Data: FeedNoticeData{Code: FeedNoticeAgentRestarted, ReasonCode: "process_exited"},
			FallbackText: "Agent restarted"}, ""),
		peerTool(),
	}, Before: feedCursor("before", 4201), Changes: feedCursor("changes", 4310)}
}

func exampleFeedOlder() FeedPage {
	orphan := tool("e:3805", 3805, FeedToolCompleted, 3805, at(1, 1), goTest(FeedToolCompleted))
	orphan.At, orphan.TurnID, orphan.Incomplete = at(1, 1), "turn-13", &Incomplete{ReasonCode: IncompleteUnpairedResult}
	degraded := plan(3810, at(1, 30), FeedPlanStep{Text: "Bisect the failing commit", Status: "in_progress"})
	degraded.ID, degraded.OriginSeq, degraded.At, degraded.TurnID = "e:3810", 3810, at(1, 30), "turn-13"
	degraded.Data = FeedPlanData{PlanKey: FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-13"}, Items: degraded.Data.(FeedPlanData).Items}
	degraded.Incomplete = &Incomplete{ReasonCode: IncompleteTurnStartMissing}
	background := tool("t:4120", 4120, FeedToolOpen, 4120, at(7, 0), FeedToolData{Name: "Bash", Summary: "npm run dev", Description: "Start the development server", InputPreview: `{"command":"npm run dev","run_in_background":true}`,
		StartedAt: atRef(7, 0)})
	background.TurnID = "turn-15"
	background.Liveness = &FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveNotListed, CheckedThrough: 4310}
	ended := tool("t:4150", 4150, FeedToolEnded, 4199, at(9, 0), FeedToolData{Name: "Bash", Summary: "make lint", InputPreview: `{"command":"make lint"}`, StartedAt: atRef(8, 0),
		EndedReason: FeedToolEndedTurn})
	ended.TurnID = "turn-16"
	outcome := turnOutcome("e:3950", 3950, at(2, 0), at(3, 0), 60000)
	outcome.TurnID = "turn-14"
	return FeedPage{Schema: FeedSchema, Floor: 3800, Through: 4310, Range: FeedRange{FromSeq: 3801, ThroughSeq: 4200}, Items: []FeedItem{
		orphan,
		degraded,
		outcome,
		{ID: "m:msg-3990", OriginSeq: 3990, Rev: 3992, Kind: FeedSandboxMessage, At: at(4, 0), UpdatedAt: at(4, 10),
			Visibility: show(FeedShowPeers), State: "delivered", Data: FeedSandboxMessageData{Direction: FeedSandboxReceived, Sandbox: "Indigo",
				Agent: "codex", MessageID: "msg-3990", Text: "The API change is merged; rebase when you can."},
			FallbackText: "Message from another sandbox"},
		background,
		ended,
	}}
}

func exampleFeedChanges() FeedChanges {
	completed := raceTests()
	completed.OutputPreview, completed.ExitCode, completed.DurationMS, completed.CompletedAt = "ok  \texample.com/app\t4.810s", intRef(0), int64Ref(180000), atRef(16, 0)
	ended := readBuild()
	ended.EndedReason = FeedToolEndedTurn
	return FeedChanges{Schema: FeedSchema, Floor: 3800, Through: 4342, Items: []FeedItem{
		tool("t:4270", 4270, FeedToolCompleted, 4335, at(16, 0), completed),
		tool("t:4275", 4275, FeedToolEnded, 4340, at(16, 30), ended),
		plan(4336, at(16, 5), FeedPlanStep{Text: "Reproduce the failure", Status: "completed"},
			FeedPlanStep{Text: "Fix the build step", Status: "completed"}, FeedPlanStep{Text: "Run the race tests", Status: "completed"}),
		agentMessage("delivered", 4320, at(14, 3)),
		text("e:4338", 4338, at(16, 20), FeedAgentText, "All tests pass, the race report is attached."),
		turnOutcome("e:4340", 4340, at(10, 2), at(16, 30), 388000),
	},
		// The request listed t:4270 and t:4275, whose durable state changed
		// (in items), and t:4120, still open: its liveness only.
		Liveness: []FeedLivenessUpdate{{ID: "t:4120", Liveness: FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveNotListed, CheckedThrough: 4342}}},
		Next:     feedCursor("changes", 4342)}
}

// exampleFeedChangesMore: the budget cut the answer after the events through
// 4380 were served; the facts read reach 4420.
func exampleFeedChangesMore() FeedChanges {
	items := []FeedItem{}
	for index, seq := range []uint64{4352, 4365, 4378} {
		item := text(fmt.Sprintf("e:%d", seq), seq, at(17, index*10), FeedAgentText, fmt.Sprintf("Part %d of the long report.", index+1))
		item.TurnID = "turn-18"
		items = append(items, item)
	}
	return FeedChanges{Schema: FeedSchema, Floor: 3800, Through: 4420, Items: items, Liveness: []FeedLivenessUpdate{}, Next: feedCursor("changes", 4380), More: true}
}

func reorderMessage(revision int, body string, rev uint64, updated time.Time) FeedItem {
	return FeedItem{ID: "m:msg-20", OriginSeq: 20, Rev: rev, Kind: FeedUserMessage, At: at(0, 20), UpdatedAt: updated, Visibility: show(FeedShowInput),
		State: "accepted", Data: FeedMessageData{ID: "msg-20", To: "primary", State: "accepted", Delivery: "steer", Revision: revision, Text: body,
			Attachments: []Attachment{}, AcceptedAt: at(0, 20)}, FallbackText: "Your message"}
}

// The older page and the change below can reach a client in either order:
// the element of the larger rev stays. The page also covers the start of
// turn-2 (seq 40) without its plan, whose first snapshot (104) is past the
// page's through; the plan from changes stays, whatever came first.
func exampleReorderOlder() FeedPage {
	return FeedPage{Schema: FeedSchema, Floor: 0, Through: 100, Range: FeedRange{FromSeq: 1, ThroughSeq: 60}, Items: []FeedItem{
		reorderMessage(1, "Deploy to staging", 20, at(0, 20)),
	}}
}

func exampleReorderChanges() FeedChanges {
	plan := primary(FeedItem{ID: "p:40", OriginSeq: 40, Rev: 104, Kind: FeedPlan, At: at(0, 40), UpdatedAt: at(1, 44), Visibility: show(FeedShowPrimary),
		Data:         FeedPlanData{PlanKey: FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-2"}, Items: []FeedPlanStep{{Text: "Deploy", Status: "in_progress"}}},
		FallbackText: "Plan"}, "turn-2")
	return FeedChanges{Schema: FeedSchema, Floor: 0, Through: 110, Items: []FeedItem{
		plan,
		reorderMessage(2, "Deploy to staging, then run the smoke tests", 105, at(1, 45)),
	}, Liveness: []FeedLivenessUpdate{}, Next: feedCursor("changes", 110)}
}

func notice(id string, seq uint64, data FeedNoticeData, visibility FeedVisibility, fallback string) FeedItem {
	return FeedItem{ID: id, OriginSeq: seq, Rev: seq, Kind: FeedNotice, At: at(19, 0), UpdatedAt: at(19, 0), Visibility: visibility, Data: data,
		FallbackText: fallback}
}

// exampleFeedItems is every kind and state alone.
func exampleFeedItems() map[string]FeedItem {
	running := tool("t:4270", 4270, FeedToolOpen, 4270, at(13, 0), raceTests())
	running.Liveness = live(FeedLiveRunning, 4310)
	reconnecting := running
	reconnecting.Liveness = live(FeedLiveReconnecting, 4318)
	reconnecting.Liveness.ConnectionLostAt = atRef(13, 40)
	unknown := running
	unknown.Liveness = &FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveNotListed, CheckedThrough: 4325}
	ended := readBuild()
	ended.EndedReason = FeedToolEndedTurn
	orphan := tool("e:3805", 3805, FeedToolCompleted, 3805, at(1, 1), goTest(FeedToolCompleted))
	orphan.At, orphan.Incomplete = at(1, 1), &Incomplete{ReasonCode: IncompleteUnpairedResult}
	legacy := tool("e:1200", 1200, FeedToolCompleted, 1200, at(0, 30), goTest(FeedToolCompleted))
	legacy.At, legacy.TurnID, legacy.Generation, legacy.Incomplete = at(0, 30), "", 0, &Incomplete{ReasonCode: IncompleteLegacyScope}
	roleless := legacy
	roleless.ID, roleless.OriginSeq, roleless.Rev, roleless.Role, roleless.Agent = "e:900", 900, 900, "", ""
	roleless.Visibility = show(FeedShowSystem, FeedShowTools)
	gap := running
	gap.Rev, gap.UpdatedAt, gap.Liveness, gap.Incomplete = 4312, at(13, 50), &FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveNotListed, CheckedThrough: 4325},
		&Incomplete{ReasonCode: IncompleteOutputGap}
	degraded := plan(3810, at(1, 30), FeedPlanStep{Text: "Bisect the failing commit", Status: "in_progress"})
	degraded.ID, degraded.OriginSeq, degraded.At, degraded.TurnID = "e:3810", 3810, at(1, 30), "turn-13"
	degraded.Data = FeedPlanData{PlanKey: FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-13"}, Items: degraded.Data.(FeedPlanData).Items}
	degraded.Incomplete = &Incomplete{ReasonCode: IncompleteTurnStartMissing}
	composed := userMessage("delivered", "", 4230, at(10, 2))
	message := composed.Data.(FeedMessageData)
	// Only the part of the old message known to be user text survives.
	message.Text, message.Incomplete = "Run the tests", &Incomplete{ReasonCode: IncompleteTextComposed}
	composed.Data = message
	hidden := composed
	message.Text = ""
	hidden.Data = message
	hidden.FallbackText = "Message text unavailable. See the attached file."
	failedOutcome := peer(FeedItem{ID: "e:4199", OriginSeq: 4199, Rev: 4199, Kind: FeedTurnOutcome, At: at(9, 0), UpdatedAt: at(9, 0),
		Visibility: show(FeedShowPeer), State: "failed", Data: FeedTurnOutcomeData{Status: "failed", ReasonCode: "rate_limited",
			DurationMS: int64Ref(4200), Model: "gpt-6.1-sol", Effort: "high", OutputGap: true}, FallbackText: "Turn failed"}, "turn-3")
	ahead := running
	ahead.Liveness = &FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveStateAhead, CheckedThrough: 4310}
	// After a restart the stored state still lists the call; no runner
	// holds it yet.
	absent := running
	absent.Liveness = &FeedLiveness{State: FeedLiveUnknown, ReasonCode: FeedLiveRunnerAbsent, CheckedThrough: 4310}
	duplicate := tool("e:4243", 4243, FeedToolCompleted, 4243, at(11, 2), goTest(FeedToolCompleted))
	duplicate.At, duplicate.Incomplete = at(11, 2), &Incomplete{ReasonCode: IncompleteUnpairedResult}
	// A Codex result in another turn than its start, next to it in their
	// series.
	crossed := peerTool()
	crossed.Incomplete = &Incomplete{ReasonCode: IncompleteCrossTurn}
	// A start followed by another start of its id: ended, with the later
	// start's seq as its rev.
	reused := tool("t:4240", 4240, FeedToolEnded, 4244, at(11, 3), goTest(""))
	reused.Incomplete = &Incomplete{ReasonCode: IncompleteToolIDReused}
	// A step longer than FeedPlanStepBytes is cut, and the plan marked.
	long := plan(4263, at(12, 6))
	long.Data = FeedPlanFrom(FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-17"}, []FeedPlanStep{
		{Text: strings.Repeat("Check the build of every package listed. ", 60), Status: "in_progress"}, {Text: "Run the race tests", Status: "pending"}})
	items := map[string]FeedItem{
		"tool_open_state_ahead":      ahead,
		"tool_open_runner_absent":    absent,
		"tool_result_after_result":   duplicate,
		"tool_completed_cross_turn":  crossed,
		"tool_ended_id_reused":       reused,
		"plan_truncated":             long,
		"user_message_accepted":      userMessage("accepted", "", 4201, at(10, 0)),
		"user_message_sending":       userMessage("sending", "", 4228, at(10, 1)),
		"user_message_requeued":      userMessage("accepted", "", 4229, at(10, 1)),
		"user_message_delivered":     userMessage("delivered", "", 4230, at(10, 2)),
		"user_message_unknown":       userMessage("unknown", "process_exited", 4231, at(10, 5)),
		"user_message_failed":        userMessage("failed", "delivery_failed", 4231, at(10, 5)),
		"user_message_canceled":      userMessage("canceled", "canceled", 4229, at(10, 1)),
		"user_message_text_composed": composed,
		"user_message_text_hidden":   hidden,
		"agent_message":              agentMessage("delivered", 4320, at(14, 3)),
		"sandbox_message_sent": primary(FeedItem{ID: "m:msg-4305", OriginSeq: 4305, Rev: 4305, Kind: FeedSandboxMessage, At: at(15, 10), UpdatedAt: at(15, 10),
			Visibility: show(FeedShowPeers), State: "admitted", Data: FeedSandboxMessageData{Direction: FeedSandboxSent, Sandbox: "Indigo",
				MessageID: "msg-4305", Text: "Rebased; please re-run your checks.", Admission: "admitted"}, FallbackText: "Message to another sandbox"}, "turn-17"),
		"thinking_shortened_in_storage": primary(FeedItem{ID: "e:4232", OriginSeq: 4232, Rev: 4232, Kind: FeedThinking, At: at(10, 3), UpdatedAt: at(10, 3),
			Visibility: show(FeedShowPrimary), Data: FeedTextData{Text: "The log points at the build step", ShortenedInStorage: true},
			FallbackText: "Thinking"}, "turn-17"),
		"agent_text_truncated": primary(FeedItem{ID: "e:4236", OriginSeq: 4236, Rev: 4236, Kind: FeedAgentText, At: at(10, 4), UpdatedAt: at(10, 4),
			Visibility: show(FeedShowPrimary), Data: FeedTextData{Text: "The beginning of a reply too large for one element…", Truncated: true},
			FallbackText: "Agent reply"}, "turn-17"),
		"tool_open_running":         running,
		"tool_open_reconnecting":    reconnecting,
		"tool_open_unknown":         unknown,
		"tool_open_output_gap":      gap,
		"tool_completed":            tool("t:4240", 4240, FeedToolCompleted, 4241, at(11, 1), goTest(FeedToolCompleted)),
		"tool_failed":               tool("t:4240", 4240, FeedToolFailed, 4241, at(11, 1), goTest(FeedToolFailed)),
		"tool_ended":                tool("t:4275", 4275, FeedToolEnded, 4340, at(16, 30), ended),
		"tool_peer":                 peerTool(),
		"tool_peer_reads_a_file":    peerRead(),
		"tool_result_without_start": orphan,
		"tool_result_legacy_scope":  legacy,
		"tool_without_role":         roleless,
		"plan":                      plan(4260, at(12, 0), FeedPlanStep{Text: "Reproduce the failure", Status: "completed"}),
		"plan_cleared":              plan(4262, at(12, 5)),
		"plan_turn_start_missing":   degraded,
		"turn_outcome_completed":    turnOutcome("e:4340", 4340, at(10, 2), at(16, 30), 388000),
		"turn_outcome_local_command": primary(FeedItem{ID: "e:4341", OriginSeq: 4341, Rev: 4341, Kind: FeedTurnOutcome, At: at(16, 31), UpdatedAt: at(16, 31),
			Visibility: show(FeedShowPrimary), State: "completed", Data: FeedTurnOutcomeData{Status: "completed", LocalCommandResult: new("Working tree clean.")}, FallbackText: "Turn done"}, "turn-18"),
		"turn_outcome_failed":       failedOutcome,
		"file_export":               fileExport(),
		"notice_conversation_ready": notice("e:5", 5, FeedNoticeData{Code: FeedNoticeConversationReady}, show(FeedShowSystem), "Conversation ready"),
		"notice_conversation_stopped": notice("e:4400", 4400, FeedNoticeData{Code: FeedNoticeConversationStopped, ReasonCode: "user_stopped"},
			show(FeedShowSystem), "Conversation stopped"),
		"notice_agent_failed": peer(notice("e:4301", 4301, FeedNoticeData{Code: FeedNoticeAgentFailed, ReasonCode: "start_failed"}, show(FeedShowSystem),
			"Agent failed"), ""),
		"notice_turn_cancel_completed": withState(primary(notice("e:4380", 4380, FeedNoticeData{Code: FeedNoticeTurnCancel}, show(FeedShowSystem), "Turn canceled"), "turn-18"), FeedCancelCompleted),
		"notice_turn_cancel_failed":    withState(primary(notice("e:4381", 4381, FeedNoticeData{Code: FeedNoticeTurnCancel, ReasonCode: "provider_refused"}, show(FeedShowSystem), "Cancel failed"), "turn-18"), FeedCancelFailed),
		"notice_turn_cancel_unknown":   withState(primary(notice("e:4382", 4382, FeedNoticeData{Code: FeedNoticeTurnCancel, ReasonCode: "process_exited"}, show(FeedShowSystem), "Cancel outcome unknown"), "turn-18"), FeedCancelUnknown),
		"notice_turn_cancel_noop":      withState(primary(notice("e:4383", 4383, FeedNoticeData{Code: FeedNoticeTurnCancel, ReasonCode: "target_ended"}, show(FeedShowSystem), "Nothing to cancel"), "turn-18"), FeedCancelNoop),
		"notice_message_refused": peer(notice("e:4390", 4390, FeedNoticeData{Code: FeedNoticeMessageRefused, ReasonCode: "inbox_full", From: "peer", To: "primary"},
			show(FeedShowPeers), "Message refused"), ""),
		"notice_sandbox_message_refused": primary(notice("e:4391", 4391, FeedNoticeData{Code: FeedNoticeSandboxRefused, ReasonCode: "sandbox_not_found", Sandbox: "Indigo"},
			show(FeedShowPeers), "Message to another sandbox refused"), "turn-18"),
		"notice_context_compacted": primary(notice("e:4392", 4392, FeedNoticeData{Code: FeedNoticeContextCompacted, ReasonCode: "auto"}, show(FeedShowPrimary),
			"Context compacted"), "turn-18"),
		"notice_output_lost": primary(notice("e:4395", 4395, FeedNoticeData{Code: FeedNoticeOutputLost, ReasonCode: "journal_rotated"}, show(FeedShowSystem),
			"Agent output was lost"), ""),
	}
	return items
}

func withState(item FeedItem, state string) FeedItem {
	item.State = state
	return item
}

// A stored plan is bounded the same way wherever it is sent: a very long
// first step and very many steps both fit one element, cut on a rune
// boundary and marked; a cleared plan is empty and not truncated.
func TestFeedPlanIsBounded(t *testing.T) {
	key := FeedPlanKey{Role: "primary", Generation: 1, TurnID: "turn-1"}
	if cleared := FeedPlanFrom(key, nil); len(cleared.Items) != 0 || cleared.Truncated || cleared.Items == nil {
		t.Fatalf("cleared plan = %+v", cleared)
	}
	if small := FeedPlanFrom(key, []FeedPlanStep{{Text: "a", Status: "pending"}}); small.Truncated || len(small.Items) != 1 {
		t.Fatalf("small plan = %+v", small)
	}
	long := FeedPlanFrom(key, []FeedPlanStep{{Text: strings.Repeat("é", 3<<20), Status: "in_progress"}})
	if !long.Truncated || len(long.Items[0].Text) > FeedPlanStepBytes || !utf8.ValidString(long.Items[0].Text) {
		t.Fatalf("long step: truncated %v, %d bytes, valid %v", long.Truncated, len(long.Items[0].Text), utf8.ValidString(long.Items[0].Text))
	}
	steps := make([]FeedPlanStep, 100_000)
	for index := range steps {
		steps[index] = FeedPlanStep{Text: strings.Repeat("\x01", 4<<10), Status: "pending"} // a control byte escapes to six
	}
	many := FeedPlanFrom(key, steps)
	if !many.Truncated || len(many.Items) != FeedPlanSteps {
		t.Fatalf("many steps: truncated %v, %d steps", many.Truncated, len(many.Items))
	}
	item := FeedItem{ID: "p:1", Kind: FeedPlan, Visibility: show(FeedShowPrimary), Data: many, FallbackText: "Plan"}
	encoded, err := json.Marshal(item)
	if err != nil || len(encoded) > FeedItemBytes {
		t.Fatalf("the largest plan is %d bytes, over %d (%v)", len(encoded), FeedItemBytes, err)
	}
	again := FeedPlanFrom(key, steps)
	if fmt.Sprint(again) != fmt.Sprint(many) {
		t.Fatal("the same snapshot was bounded differently")
	}
}

// feedClient keeps a conversation's feed by the client's rules of the
// package comment, only as far as the tests below need them.
type feedClient struct {
	floor uint64
	items map[string]FeedItem
}

func (c *feedClient) raise(floor uint64) {
	c.floor = max(c.floor, floor)
	for id, item := range c.items {
		if item.OriginSeq <= c.floor {
			delete(c.items, id)
		}
	}
}

func (c *feedClient) take(item FeedItem) {
	if held, ok := c.items[item.ID]; item.OriginSeq > c.floor && (!ok || item.Rev >= held.Rev) {
		c.items[item.ID] = item
	}
}

func (c *feedClient) page(page FeedPage) {
	c.raise(page.Floor)
	listed := map[string]bool{}
	for _, item := range page.Items {
		listed[item.ID] = true
	}
	for id, held := range c.items {
		if !listed[id] && held.OriginSeq >= page.Range.FromSeq && held.OriginSeq <= page.Range.ThroughSeq && held.Rev <= page.Through {
			delete(c.items, id)
		}
	}
	for _, item := range page.Items {
		c.take(item)
	}
}

func (c *feedClient) changes(changes FeedChanges) {
	c.raise(changes.Floor)
	for _, item := range changes.Items {
		c.take(item)
	}
}

// exampleFloorBefore is a tail before the floor rises: a tool paired with
// its result and a plan whose turn began at 4231.
func exampleFloorBefore() FeedPage {
	return FeedPage{Schema: FeedSchema, Floor: 3800, Through: 4310, Range: FeedRange{FromSeq: 4231, ThroughSeq: 4310}, Items: []FeedItem{
		plan(4263, at(12, 6), FeedPlanStep{Text: "Run the race tests", Status: "in_progress"}),
		tool("t:4240", 4240, FeedToolCompleted, 4241, at(11, 1), goTest(FeedToolCompleted)),
	}, Before: feedCursor("before", 4231), Changes: feedCursor("changes", 4310)}
}

// exampleFloorTail is a fresh tail after the floor rose to 4240: the
// tool's result and the plan's later snapshot survive their starts.
func exampleFloorTail() FeedPage {
	result := tool("e:4241", 4241, FeedToolCompleted, 4241, at(11, 1), goTest(FeedToolCompleted))
	result.At, result.Incomplete = at(11, 1), &Incomplete{ReasonCode: IncompleteUnpairedResult}
	snapshot := plan(4263, at(12, 6), FeedPlanStep{Text: "Run the race tests", Status: "in_progress"})
	snapshot.ID, snapshot.OriginSeq, snapshot.At = "e:4263", 4263, at(12, 6)
	snapshot.Incomplete = &Incomplete{ReasonCode: IncompleteTurnStartMissing}
	return FeedPage{Schema: FeedSchema, Floor: 4240, Through: 4310, Range: FeedRange{FromSeq: 4241, ThroughSeq: 4310}, Items: []FeedItem{result, snapshot},
		Changes: feedCursor("changes", 4310)}
}

// A floor that removes a tool's start and a turn's start, while the tool's
// result and a later plan snapshot survive, makes two clients differ: the
// one that held the elements drops them by its next changes, which bring
// nothing new; a fresh tail shows the survivors alone. Reading the page
// again makes the first client the same as the second.
func TestFeedFloorMakesTwoClientsDiffer(t *testing.T) {
	afterFloor := FeedChanges{Schema: FeedSchema, Floor: 4240, Through: 4310, Items: []FeedItem{}, Liveness: []FeedLivenessUpdate{}, Next: feedCursor("changes", 4310)}
	Golden(t, "testdata", "feed_floor_before.json", exampleFloorBefore())
	Golden(t, "testdata", "feed_floor_changes.json", afterFloor)
	Golden(t, "testdata", "feed_floor_tail.json", exampleFloorTail())

	held := &feedClient{items: map[string]FeedItem{}}
	held.page(exampleFloorBefore())
	held.changes(afterFloor)
	fresh := &feedClient{items: map[string]FeedItem{}}
	fresh.page(exampleFloorTail())
	if len(held.items) != 0 {
		t.Fatalf("the client that held the starts keeps %v", held.items)
	}
	if _, ok := fresh.items["e:4241"]; !ok || fresh.items["e:4263"].ID == "" || len(fresh.items) != 2 {
		t.Fatalf("a fresh client has %v", fresh.items)
	}
	held.page(exampleFloorTail())
	if len(held.items) != len(fresh.items) {
		t.Fatalf("after the page again: %d and %d elements", len(held.items), len(fresh.items))
	}
}
