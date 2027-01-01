package conversation

import (
	"maps"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The short view of an event: what the stream serves. A stored
// event of the full representation keeps what the CLI sent; the stream
// serves the fields and the cuts it served before full events were stored,
// so its clients see no change. The view is a copy: the stored Data stay.

// fullOnlyFields are fields only the stored event has, of any type.
var fullOnlyFields = []string{
	"arguments_json", "result_json", "content_json", "changes_json", "content_items_json", "namespace_json",
	"command_actions_json", "cwd", "input_recovered", "instructions_follow", "asks_questions", "environment_guide",
}

// processViewFields, messengerViewFields and subagentViewFields are what a
// client sees of the new types: identity and state, never instructions,
// settings, the text of a notice or a subagent's content.
var (
	processViewFields   = []string{"reason"}
	messengerViewFields = []string{"state"}
	subagentViewFields  = []string{"kind", "phase", "tool_id", "name", "status", "tool", "parent_tool_use_id", "agent_id", "task_id", "thread_id", "reason"}
)

// ShortView is the event as the stream serves it. An event without the
// full mark (stored before) is served as stored.
func (e Event) ShortView() Event {
	if !e.Full || e.Data == nil {
		return e
	}
	data := maps.Clone(e.Data)
	// MongoDB decodes nested documents in Event.Data as bson.D. Serve the
	// author's confirmed fields as an object, including when it is empty.
	if selection, ok := data["author_selection"].(bson.D); ok {
		object := make(map[string]any, len(selection))
		for _, field := range selection {
			object[field.Key] = field.Value
		}
		data["author_selection"] = object
	}
	cut := func(key string, bound func(string) string) {
		if value, ok := data[key].(string); ok {
			data[key] = bound(value)
		}
	}
	limit := func(n int) func(string) string { return func(value string) string { return bounded(value, n) } }
	switch e.Type {
	case EventAgentText:
		cut("text", limit(textEventLimit))
	case EventAgentTool:
		cut("name", limit(nameLimit))
		cut("input", limit(toolInputLimit))
		cut("output", limit(toolOutputLimit))
		for _, key := range []string{"input", "output"} {
			if data[key] == "" {
				delete(data, key) // served only when not empty
			}
		}
	case EventAgentTodo:
		if items, ok := e.PlanItems(); ok {
			data["items"] = items
		} else {
			delete(data, "items")
		}
	case EventAgentStatus:
		cut("message", boundedFailure)
	case EventAgentTurn:
		// Local command output lives in history. Keep the existing failure
		// projection when the command result is also the failure diagnostic.
		if result, _ := data["local_command_result"].(string); result != "" && data["status"] != "completed" && data["failure"] == nil {
			data["failure"] = result
		}
		cut("failure", boundedFailure)
		delete(data, "local_command")
		delete(data, "local_command_result")
		delete(data, "truncated_for_storage")
	case EventAgentBackground:
		cut("description", limit(descriptionLimit))
	case EventAgentProcess:
		data = only(data, processViewFields)
	case EventAgentMessenger:
		data = only(data, messengerViewFields)
	case EventAgentSubagent:
		// Every served field is an identity or a label: each one is cut
		// like the provider IDs and names of the other types.
		data = only(data, subagentViewFields)
		for _, key := range subagentViewFields {
			cut(key, limit(nameLimit))
		}
	}
	for _, key := range fullOnlyFields {
		delete(data, key)
	}
	e.Data = data
	return e
}

// only keeps the named fields of data.
func only(data map[string]any, keys []string) map[string]any {
	kept := map[string]any{}
	for _, key := range keys {
		if value, ok := data[key]; ok {
			kept[key] = value
		}
	}
	return kept
}
