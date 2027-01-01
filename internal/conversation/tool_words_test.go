package conversation

import (
	"encoding/json"
	"strings"
	"testing"
)

// The browser's history has the same words of a call as the devices' feed, on
// its start alone. The stored arguments they are from stay on the server, and
// the event stream is as it was.
func TestHistoryShowsTheWordsOfACall(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	session, thread := h.snapshot().View(Primary).ConversationID, h.snapshot().View(Peer).ConversationID
	claude := func(kind, block string) {
		h.executions.push(h.executionOf(Primary), "stdout", `{"type":"`+kind+`","session_id":"`+session+`","parent_tool_use_id":null,"message":{"role":"`+kind+`","content":[`+block+`]}}`+"\n")
	}
	codex := func(method, id, command, actions string) {
		shell, _ := json.Marshal("/opt/pandbox/runtime/bin/bash -lc '" + command + "'")
		h.executions.push(h.executionOf(Peer), "stdout", `{"method":"`+method+`","params":{"threadId":"`+thread+`","turnId":"turn-1","item":{"type":"commandExecution","id":"`+id+`","command":`+string(shell)+`,"commandActions":`+actions+`}}}`+"\n")
	}
	type words struct{ description, action string }
	want := map[string]words{}
	for id, test := range map[string]struct {
		tool, arguments string
		want            words
	}{
		"described":   {"Bash", `{"command":"tail bot.log","description":" Check\nthe bot log","private":"PRIVATE"}`, words{description: "Check the bot log"}},
		"undescribed": {"Bash", `{"command":"tail bot.log","private":"PRIVATE"}`, words{}},
		"subagent":    {"Agent", `{"description":"Find the caller","prompt":"PRIVATE"}`, words{description: "Find the caller"}},
		"mcp":         {"mcp__tracker__create", `{"title":"A task","description":"The whole text of a task"}`, words{}},
	} {
		want[id] = test.want
		claude("assistant", `{"type":"tool_use","id":"`+id+`","name":"`+test.tool+`","input":`+test.arguments+`}`)
		claude("user", `{"type":"tool_result","tool_use_id":"`+id+`","content":"ok"}`)
	}
	read := `[{"type":"read","command":"cat src/app.go","name":"app.go","path":"/PRIVATE/src/app.go"}]`
	for id, command := range map[string]string{"cat": "cat src/app.go", "pipeline": "cat src/app.go | tee copy.go"} {
		want[id] = words{}
		codex("item/started", id, command, read)
		codex("item/completed", id, command, read)
	}
	want["cat"] = words{action: `{"kind":"read","name":"app.go"}`}

	h.eventually("both halves of every call", func() bool { return len(h.eventsOf(EventAgentTool)) == 2*len(want) })
	for _, event := range h.eventsOf(EventAgentTool) {
		id, phase := event.Data["tool_id"].(string), event.Data["phase"].(string)
		expected := want[id]
		if phase != "started" {
			expected = words{}
		}
		raw, err := json.Marshal(event.historyWire())
		if err != nil {
			t.Fatal(err)
		}
		var shown struct {
			Data struct {
				Description *string
				Action      json.RawMessage
			}
		}
		if err := json.Unmarshal(raw, &shown); err != nil {
			t.Fatal(err)
		}
		got := words{action: string(shown.Data.Action)}
		if shown.Data.Description != nil {
			if got.description = *shown.Data.Description; got.description == "" {
				t.Errorf("%s %s: an empty description is shown", id, phase)
			}
		}
		if got != expected {
			t.Errorf("%s %s: %+v, want %+v", id, phase, got, expected)
		}
		if text := string(raw); strings.Contains(text, "PRIVATE") || strings.Contains(text, "_json") {
			t.Errorf("%s %s shows stored arguments: %s", id, phase, text)
		}
		for _, field := range []string{"description", "action", "arguments_json", "command_actions_json"} {
			if _, present := event.ShortView().Data[field]; present {
				t.Errorf("%s %s: the event stream has %s", id, phase, field)
			}
		}
	}
}

// An event from before the arguments were stored has no words to show.
func TestHistoryOfAnOldCallHasNoWords(t *testing.T) {
	for _, name := range []string{"Bash", "shell", "Agent"} {
		event := Event{Type: EventAgentTool, Role: Primary, Data: map[string]any{"phase": "started", "tool_id": "A", "name": name, "input": "cat notes.txt"}}
		if data := event.historyWire().Data; len(data) != 4 {
			t.Errorf("%s: history = %v", name, data)
		}
	}
}
