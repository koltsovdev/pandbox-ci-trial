package mobilefeed

import (
	"encoding/json"
	"strings"
	"testing"

	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// described is the row and the whole answer for a call whose start has
// these arguments.
func described(t *testing.T, name, input, arguments string) (v.FeedToolData, string) {
	t.Helper()
	var j journal
	start := j.tool("A", "started")
	start.Data["name"], start.Data["input"] = name, input
	if arguments != "" {
		start.Data["arguments_json"] = arguments
	}
	result := j.tool("A", "completed")
	result.Data["name"], result.Data["output"] = name, "done"
	page := j.answer(t, Query{}).(v.FeedPage)
	if len(page.Items) != 1 {
		t.Fatalf("items: %+v", page.Items)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return page.Items[0].Data.(v.FeedToolData), string(raw)
}

func TestFeedToolDescription(t *testing.T) {
	long := strings.Repeat("a", v.FeedToolDescriptionBytes-1)
	for _, test := range []struct{ name, tool, arguments, want string }{
		{"command", "Bash", `{"command":"ls","description":"Check the bot log"}`, "Check the bot log"},
		{"shell", "shell", `{"description":"List files"}`, "List files"},
		{"subagent", "Agent", `{"description":"Find the caller","prompt":"p"}`, "Find the caller"},
		{"task", "Task", `{"description":"Find the caller","prompt":"p"}`, "Find the caller"},
		{"one line", "Bash", `{"description":"  Check\n\tthe   bot\r\nlog "}`, "Check the bot log"},
		{"at the limit", "Bash", `{"description":"` + long + `b"}`, long + "b"},
		{"past the limit", "Bash", `{"description":"` + long + `bc"}`, long + "b"},
		{"cut before a split rune", "Bash", `{"description":"` + long + `é"}`, long},
		{"MCP tool", "mcp__tracker__create", `{"description":"The whole text of a task"}`, ""},
		{"MCP tool named like a command", "mcp__host__bash", `{"description":"The whole text of a task"}`, ""},
		{"another tool", "Read", `{"description":"d"}`, ""},
		{"no description", "Bash", `{"command":"ls"}`, ""},
		{"nested only", "Bash", `{"options":{"description":"d"}}`, ""},
		{"blank", "Bash", `{"description":" \n "}`, ""},
		{"null", "Bash", `{"description":null}`, ""},
		{"number", "Bash", `{"description":5}`, ""},
		{"object", "Bash", `{"description":{"text":"d"}}`, ""},
		{"shortened arguments", "Bash", `{"description":"d","command":"l`, ""},
		{"not an object", "Bash", `["description"]`, ""},
		{"no arguments", "Bash", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, raw := described(t, test.tool, "ls", test.arguments)
			if data.Description != test.want {
				t.Fatalf("description %q, want %q", data.Description, test.want)
			}
			if strings.Contains(raw, `"description"`) != (test.want != "") {
				t.Fatalf("an empty description has to be absent: %s", raw)
			}
		})
	}
}

// The preview of a long command is cut, its description is not lost, and no
// other argument reaches the answer.
func TestFeedToolDescriptionIsTheOnlyArgumentServed(t *testing.T) {
	command := strings.Repeat("x", v.FeedToolInputPreviewBytes+1)
	data, raw := described(t, "Bash", command,
		`{"command":"`+command+`","timeout":987654,"private":"DO_NOT_EXPORT","env":{"KEY":"DO_NOT_EXPORT"},"description":"Check the bot log"}`)
	if data.Description != "Check the bot log" || !data.InputTruncated || data.InputPreview != command[:v.FeedToolInputPreviewBytes] {
		t.Fatalf("row: %+v", data)
	}
	for _, private := range []string{"DO_NOT_EXPORT", "private", "987654", "arguments_json"} {
		if strings.Contains(raw, private) {
			t.Fatalf("the answer has %q", private)
		}
	}
}

// A completion repeats neither the arguments nor the description: without
// the start of the call the row has none.
func TestFeedToolDescriptionNeedsTheStart(t *testing.T) {
	var j journal
	j.tool("A", "started").Data["arguments_json"] = `{"description":"Check the bot log"}`
	j.tool("A", "completed").Data["output"] = "done"
	j.floor = 1
	page := j.answer(t, Query{}).(v.FeedPage)
	if len(page.Items) != 1 || page.Items[0].Data.(v.FeedToolData).Description != "" {
		t.Fatalf("items: %+v", page.Items)
	}
}
