package mobilefeed

import (
	"encoding/json"
	"strings"

	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// toolDescription is the line an agent wrote about a command or a subagent
// it starts. It is read from the arguments stored with the start of the
// call, not from its input: the input of a command is the command alone.
// Nothing else of the arguments leaves the server. Other tools have no such
// line: the description an MCP tool takes may be the whole text of a task.
func toolDescription(name string, start Event) string {
	switch strings.ToLower(name) {
	case "bash", "shell", "agent", "task":
	default:
		return ""
	}
	var arguments map[string]json.RawMessage
	if json.Unmarshal([]byte(str(start.Data, "arguments_json")), &arguments) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(arguments["description"], &text) != nil {
		return ""
	}
	line, _ := cut(strings.Join(strings.Fields(text), " "), v.FeedToolDescriptionBytes)
	return line
}
