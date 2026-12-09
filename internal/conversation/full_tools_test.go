package conversation

import (
	"encoding/json"
	"strings"
	"testing"
)

// The stored event of a tool keeps what the CLI sent: its input and output
// whole past every short-view bound, its JSON fields as the exact text, and
// an empty input or output apart from an absent one. The stream's short
// view of the same event stays cut and leaves empty ones out.
func TestToolEventsStoreWhatTheCLISent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	session, thread := h.snapshot().View(Primary).ConversationID, h.snapshot().View(Peer).ConversationID
	marshal := func(v any) string {
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded) + "\n"
	}
	claudeRow := func(kind string, block map[string]any) string {
		return marshal(map[string]any{"type": kind, "session_id": session, "parent_tool_use_id": nil, "uuid": "u-" + block["type"].(string),
			"timestamp": "2026-11-12T21:20:23.330Z", "message": map[string]any{"role": kind, "content": []any{block}}})
	}
	codexItem := func(item map[string]any) string {
		return marshal(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": "turn-1", "item": item}})
	}
	longInput, longOutput := strings.Repeat("é", 1_500), strings.Repeat("ж", 5_000)
	arguments := `{"command":"` + longInput + `","description":"d"}`
	result := `{"content":[{"type":"text","text":"` + longOutput + `"}],"structuredContent":null}`
	primary, peer := h.executionOf(Primary), h.executionOf(Peer)
	for _, row := range []string{
		claudeRow("assistant", map[string]any{"type": "tool_use", "id": "toolu_long", "name": "Bash", "input": json.RawMessage(arguments)}),
		claudeRow("user", map[string]any{"type": "tool_result", "tool_use_id": "toolu_long", "content": longOutput}),
		claudeRow("user", map[string]any{"type": "tool_result", "tool_use_id": "toolu_empty", "content": ""}),
		claudeRow("user", map[string]any{"type": "tool_result", "tool_use_id": "toolu_none"}),
	} {
		h.executions.push(primary, "stdout", row)
	}
	for _, row := range []string{
		codexItem(map[string]any{"type": "commandExecution", "id": "c-long", "command": longInput, "cwd": "", "status": "completed", "aggregatedOutput": longOutput, "exitCode": 0}),
		codexItem(map[string]any{"type": "commandExecution", "id": "c-empty", "command": "", "status": "completed", "aggregatedOutput": "", "exitCode": 0}),
		codexItem(map[string]any{"type": "commandExecution", "id": "c-none", "status": "completed", "exitCode": 0}),
		codexItem(map[string]any{"type": "mcpToolCall", "id": "mcp-long", "server": "s", "tool": "t", "status": "completed",
			"arguments": json.RawMessage(arguments), "result": json.RawMessage(result)}),
	} {
		h.executions.push(peer, "stdout", row)
	}
	stored := map[string]Event{}
	h.eventually("tool events stored", func() bool {
		for _, e := range h.eventsOf(EventAgentTool) {
			stored[e.Data["tool_id"].(string)+"/"+e.Data["phase"].(string)] = e
		}
		return len(stored) == 8
	})
	field := func(key, name string) (any, bool) {
		e, ok := stored[key]
		if !ok {
			t.Fatalf("no event %s among %v", key, stored)
		}
		value, present := e.Data[name]
		return value, present
	}
	for _, c := range []struct {
		key, name string
		want      any // nil: absent
	}{
		{"toolu_long/started", "arguments_json", arguments},
		{"toolu_long/started", "input", longInput},
		{"toolu_long/completed", "input", bounded(longInput, toolInputLimit)},
		{"toolu_long/completed", "input_recovered", true},
		{"toolu_long/completed", "output", longOutput},
		{"toolu_empty/completed", "output", ""},
		{"toolu_none/completed", "output", nil},
		{"c-long/completed", "input", longInput},
		{"c-long/completed", "output", longOutput},
		{"c-long/completed", "cwd", ""},
		{"c-empty/completed", "input", ""},
		{"c-empty/completed", "output", ""},
		{"c-none/completed", "input", nil},
		{"c-none/completed", "output", nil},
		{"c-none/completed", "cwd", nil},
		{"mcp-long/completed", "input", arguments},
		{"mcp-long/completed", "result_json", result},
		{"mcp-long/completed", "output", longOutput},
	} {
		value, present := field(c.key, c.name)
		if c.want == nil && present || c.want != nil && value != c.want {
			t.Errorf("%s %s = %.40q (present %v), want %.40q", c.key, c.name, value, present, c.want)
		}
	}
	for key, e := range stored {
		view := e.ShortView().Data
		for _, name := range []string{"input", "output"} {
			if value, ok := view[name]; ok && value == "" {
				t.Errorf("short view of %s serves an empty %s", key, name)
			}
		}
		if output, ok := view["output"].(string); ok && len([]rune(output)) > toolOutputLimit+1 {
			t.Errorf("short view of %s serves %d runes of output", key, len([]rune(output)))
		}
		for _, name := range fullOnlyFields {
			if _, ok := view[name]; ok {
				t.Errorf("short view of %s serves %s", key, name)
			}
		}
	}
}

// The short view of agent.subagent serves only identities and labels, each
// one cut like the other types' names; the stored event keeps them whole.
func TestSubagentShortViewIsBounded(t *testing.T) {
	long := strings.Repeat("ж", 3*nameLimit)
	data := map[string]any{"text": "subagent content"}
	for _, key := range subagentViewFields {
		data[key] = long
	}
	event := Event{Type: EventAgentSubagent, Full: true, Data: data}
	view := event.ShortView().Data
	if _, ok := view["text"]; ok {
		t.Fatal("the short view serves a subagent's content")
	}
	for _, key := range subagentViewFields {
		if value, _ := view[key].(string); value != bounded(long, nameLimit) {
			t.Errorf("%s served with %d bytes", key, len(value))
		}
	}
	if event.Data["status"] != long {
		t.Fatal("the stored event was cut")
	}
}
