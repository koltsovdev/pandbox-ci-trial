package conversation

import (
	"reflect"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type placedHistoryEvent struct {
	WireEvent
	Placement anchorplacement.HistoryPlacement `json:"placement"`
}

func (event WireEvent) withPlacement(placement anchorplacement.HistoryPlacement) placedHistoryEvent {
	return placedHistoryEvent{WireEvent: event, Placement: placement}
}

// historyWire projects only fields the owner can see in the feed. It applies
// to older events as well as full events and never forwards arbitrary BSON.
func (e Event) historyWire() WireEvent {
	e = e.ForConversations()
	fields := ""
	switch e.Type {
	case EventConversationStatus:
		fields = "status reason instructions_follow asks_questions environment_guide"
	case EventAgentFileExport:
		fields = "export_id name size"
	case EventAgentOutputGap:
		fields = "from_cursor through_cursor reason"
	case EventAgentBackground:
		fields = "task_id phase description status"
	case EventAgentStream:
		fields = "state"
	case EventConversationResumed:
		fields = "reason"
	case EventAgentProcess:
		fields = "reason"
		resume := historyObject(e.Data["settings"])["resume"] == true
		if e.Data["instructions"] != instructionsMark && usesStartInstructions(e.Agent, resume) {
			fields += " instructions"
		}
	case EventAgentMessenger:
		fields = "state text"
	case EventAgentStatus:
		fields = "state reason message exit_code stderr_tail"
	case EventAgentText:
		fields = "text"
	case EventAgentReasoning:
		fields = "text item_id truncated_for_storage"
	case EventAgentTool:
		fields = "tool_id name phase input output input_recovered is_error duration_ms exit_code started_at completed_at"
	case EventAgentTurn:
		fields = "phase status kind model effort service_tier reason failure duration_ms started_at completed_at output_gap local_command local_command_result truncated_for_storage"
	case EventAgentContext:
		fields = "model used window threshold percentage_base limit percentage"
	case EventAgentCompact:
		fields = "occurrence_id trigger threshold before_tokens after_tokens"
	case EventMessage:
		fields = "message_id from to from_agent to_agent text"
	case EventMessageRefused:
		fields = "from to code reason"
	case EventMessageDelivered, EventMessageDropped, EventMessageSending, EventMessageUnknown, EventMessageRequeued:
		fields = "message_id to turn_id reason generation"
	case EventMessageEdited:
		fields = "message_id revision text"
	case EventUserInput:
		fields = "message_id to text delivery client_ref question_id"
	case EventAgentNotice, EventAgentNoticeDelivered:
		fields = "message_id to reason text"
	case EventOperationState:
		fields = "operation_id kind state state_reason target_turn_id"
	case EventAgentSubagent:
		fields = "kind phase name status tool reason"
	case EventSandboxMessage:
		fields = "message_id direction text admission"
	case EventSandboxMessageRefused:
		fields = "message_id sandbox code reason"
	case EventUserQuestion:
		fields = "question_id phase question context problem recommended reason blocks_task details choice choice_label answer message_id close_reason merge_url done checked attention"
	}

	data := historyFields(e.Data, fields)
	if selection := historyFields(historyObject(e.Data["author_selection"]), "model effort"); len(selection) != 0 {
		data["author_selection"] = selection
	}
	if _, answers := data["question_id"]; answers && e.Type == EventUserInput {
		// Pandbox itself writes about a merge request.
		data["from_web"] = e.Data["from_web"] == true
	}
	if e.Type == EventUserInput || e.Type == EventMessageEdited {
		if files := historyAttachments(e.Data["attachments"]); len(files) != 0 {
			data["attachments"] = files
		}
	}
	if e.Type == EventSandboxMessage || e.Type == EventSandboxMessageRefused {
		for _, direction := range []string{"from", "to"} {
			if label := historyFields(historyObject(e.Data[direction]), "sandbox agent"); len(label) != 0 {
				data[direction] = label
			}
		}
	}
	if e.Type == EventUserQuestion {
		if options := historyObjects(e.Data["options"], "label pros cons effort_hours"); len(options) != 0 {
			data["options"] = options
		}
	}
	if e.Type == EventAgentTurn {
		if usage := historyFields(historyObject(e.Data["usage"]), strings.Join(metricOrder, " ")); len(usage) != 0 {
			data["usage"] = usage
		}
	}
	if e.Type == EventAgentTool && data["phase"] == "started" {
		// The words a device gets, without the stored arguments they are from.
		name, _ := data["name"].(string)
		if description := e.ToolDescription(name); description != "" {
			data["description"] = description
		}
		if action := e.ToolAction(); action != nil {
			data["action"] = action
		}
	}
	if e.Type == EventAgentTodo {
		if items, ok := e.PlanItems(); ok {
			data["items"] = items
		}
	}
	if e.Type == EventUserInput && e.About != nil {
		data["card"] = e.About.Card
		if e.About.Decision != nil {
			data["decision"] = e.About.Decision
		}
		if e.About.Update != nil {
			data["update"] = e.About.Update
		}
	}
	e.Data, e.FileExport, e.About = data, nil, nil
	return WireEvent{ConversationID: e.ConversationID, Event: e}
}

func historyFields(data map[string]any, fields string) map[string]any {
	kept := map[string]any{}
	for _, field := range strings.Fields(fields) {
		switch value := data[field].(type) {
		case nil:
		case time.Time:
			kept[field] = value
		case bson.DateTime:
			kept[field] = value.Time()
		default:
			scalar := reflect.ValueOf(value)
			switch scalar.Kind() {
			case reflect.String:
				kept[field] = scalar.String()
			case reflect.Bool:
				kept[field] = scalar.Bool()
			case reflect.Int, reflect.Int32, reflect.Int64:
				kept[field] = scalar.Int()
			case reflect.Uint, reflect.Uint32, reflect.Uint64:
				kept[field] = scalar.Uint()
			case reflect.Float32, reflect.Float64:
				kept[field] = scalar.Float()
			}
		}
	}
	return kept
}

func historyObject(value any) map[string]any {
	switch object := value.(type) {
	case map[string]any:
		return object
	case bson.D:
		fields := make(map[string]any, len(object))
		for _, field := range object {
			fields[field.Key] = field.Value
		}
		return fields
	}
	return nil
}

// historyObjects keeps the fields of each object of a list.
func historyObjects(value any, fields string) []map[string]any {
	objects := []map[string]any{}
	switch list := value.(type) {
	case []map[string]any:
		for _, object := range list {
			objects = append(objects, historyFields(object, fields))
		}
	case bson.A:
		for _, object := range list {
			objects = append(objects, historyFields(historyObject(object), fields))
		}
	}
	return objects
}

func historyAttachments(value any) []map[string]any {
	attachments := []map[string]any{}
	add := func(object map[string]any) {
		file, _ := object["file"].(string)
		name, valid := session.AttachmentName(file)
		if valid && name == file {
			attachment := historyFields(object, "file size")
			attachment["name"] = session.AttachmentDisplayName(file)
			attachments = append(attachments, attachment)
		}
	}
	switch files := value.(type) {
	case []map[string]any:
		for _, file := range files {
			add(file)
		}
	case bson.A:
		for _, file := range files {
			add(historyObject(file))
		}
	}
	return attachments
}

func historyInteger(value any) (int64, bool) {
	switch value := value.(type) {
	case int64:
		return value, true
	case int32:
		return int64(value), true
	case int:
		return int64(value), true
	}
	return 0, false
}
