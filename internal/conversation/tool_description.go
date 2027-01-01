package conversation

import (
	"encoding/json"
	"strings"
)

// ToolDescriptionBytes bounds the description of a call.
const ToolDescriptionBytes = 200

// ToolDescription is the line an agent wrote about a command or a subagent
// it starts. It is read from the arguments stored with the start of the
// call, not from its input: the input of a command is the command alone.
// Nothing else of the arguments leaves the server. Other tools have no such
// line: the description an MCP tool takes may be the whole text of a task. Browsers and devices get the same line.
func (e Event) ToolDescription(name string) string {
	switch strings.ToLower(name) {
	case "bash", "shell", "agent", "task":
	default:
		return ""
	}
	stored, _ := e.Data["arguments_json"].(string)
	var arguments map[string]json.RawMessage
	if json.Unmarshal([]byte(stored), &arguments) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(arguments["description"], &text) != nil {
		return ""
	}
	return oneLine(text, ToolDescriptionBytes)
}

// oneLine is text on one line, cut to limit bytes before a rune it would split.
func oneLine(text string, limit int) string {
	line := strings.Join(strings.Fields(text), " ")
	return strings.ToValidUTF8(line[:min(len(line), limit)], "")
}
