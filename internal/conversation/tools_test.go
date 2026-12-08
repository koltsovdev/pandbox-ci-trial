package conversation

import (
	"testing"
	"time"
)

// A completed tool's duration_ms is the provider's, otherwise the
// difference of its ordered source times, otherwise absent.

// A recorded Claude tool goes through the parser and trackTool: the start
// time comes from the tool_use row, the end from the tool_result row.
func TestClaudeToolDurationIsTheDifferenceOfItsSourceTimes(t *testing.T) {
	var a Participant
	var completed map[string]any
	for _, o := range observeAll(loadProtocol(t, "claude-next-mid-tool-human"), parseClaude, 0) {
		if o.kind != obsTool {
			continue
		}
		a.trackTool(o.tool, "turn-1")
		if data := toolEventData(o.tool); o.tool.ID == "toolu_27dc856a1adf4790b4bd" && o.tool.Phase == "completed" {
			completed = data
		}
	}
	// 00:04:43.581Z → 00:04:47.616Z
	if completed == nil || completed["duration_ms"] != int64(4035) {
		t.Fatalf("completed Claude tool = %+v", completed)
	}
}

func codexCompletedTool(t *testing.T, item string) map[string]any {
	t.Helper()
	line := `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":` + item + `}}`
	for _, o := range parseCodex([]byte(line)) {
		if o.kind == obsTool && o.tool.Phase == "completed" {
			return toolEventData(o.tool)
		}
	}
	t.Fatalf("no completed tool in %s", line)
	return nil
}

func TestCodexToolDurationPrefersTheProviderAndFallsBackToSourceTimes(t *testing.T) {
	command := func(times string) string {
		return `{"type":"commandExecution","id":"call_1","command":"ls","status":"completed","aggregatedOutput":"","exitCode":0` + times + `}`
	}
	for _, c := range []struct {
		name, times string
		want        any // nil: absent
	}{
		{"both times, no duration", `,"startedAtMs":1794184393534,"completedAtMs":1794184405392`, int64(11858)},
		{"native duration wins", `,"durationMs":11857,"startedAtMs":1794184393534,"completedAtMs":1794184405392`, int64(11857)},
		{"native zero wins", `,"durationMs":0,"startedAtMs":1794184393534,"completedAtMs":1794184405392`, int64(0)},
		{"equal times", `,"startedAtMs":1794184393534,"completedAtMs":1794184393534`, int64(0)},
		{"reversed times", `,"startedAtMs":1794184405392,"completedAtMs":1794184393534`, nil},
		{"no start", `,"completedAtMs":1794184405392`, nil},
		{"no end", `,"startedAtMs":1794184393534`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := codexCompletedTool(t, command(c.times))
			if duration, ok := data["duration_ms"]; c.want == nil && ok || c.want != nil && duration != c.want {
				t.Fatalf("duration_ms = %v (present %v), want %v", duration, ok, c.want)
			}
		})
	}
}

// Sub-millisecond source times are cut to whole milliseconds; a start event
// never carries a duration.
func TestToolDurationIsWholeMillisecondsOfACompletedTool(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	end := start.Add(1500 * time.Microsecond)
	if data := toolEventData(&toolObservation{ID: "t", Phase: "completed", StartedAt: &start, CompletedAt: &end}); data["duration_ms"] != int64(1) {
		t.Fatalf("completed = %+v", data)
	}
	if data := toolEventData(&toolObservation{ID: "t", Phase: "started", StartedAt: &start, CompletedAt: &end}); data["duration_ms"] != nil {
		t.Fatalf("started = %+v", data)
	}
	if data := toolEventData(&toolObservation{ID: "t", Phase: "completed", CompletedAt: &end}); data["duration_ms"] != nil {
		t.Fatalf("one source time only = %+v", data)
	}
}
