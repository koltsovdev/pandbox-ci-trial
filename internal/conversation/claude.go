package conversation

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	claudeLauncher  = "/opt/pandbox/runtime/bin/pandbox-claude-launch"
	peerServerName  = "pandbox-peer"
	peerServerNode  = "/usr/local/bin/node"
	peerServerEntry = "/opt/pandbox/runtime/pandbox-peer.mjs"
)

// claudeReadOnlyTools are denied to a Claude peer. Bash stays available: the
// peer is read-only by file-tool exclusions plus role instructions, not by
// isolation (owner decision).
var claudeReadOnlyTools = []string{"Edit", "Write", "NotebookEdit"}

// peerServerEnvironment is the environment of the pandbox-peer MCP server
// of one process. A pair without the messenger only gets send_to_peer.
// With the messenger, PANDBOX_PEER_TOOLS names the exposed tool groups:
// `peer` with a partner, `sandboxes` always. The question tools are not a
// group: their variable holds the definitions themselves.
func peerServerEnvironment(role Role, key string, paired bool, tools processTools) map[string]string {
	environment := map[string]string{"PANDBOX_PEER_KEY": key, "PANDBOX_PEER_ROLE": string(role)}
	if tools != (processTools{}) {
		var groups []string
		if paired {
			groups = append(groups, "peer")
		}
		if tools.Messenger {
			groups = append(groups, "sandboxes")
		}
		if tools.ChatFiles {
			groups = append(groups, "chat_files")
		}
		environment["PANDBOX_PEER_TOOLS"] = strings.Join(groups, ",")
	}
	if tools.Questions {
		environment[questionToolsVariable] = questionToolDefinitions
	}
	if tools.Merges {
		environment[questionToolsVariable] = mergeToolDefinitions
	}
	return environment
}

// claudeArgv starts one long-lived headless Claude process that reads
// stream-json user messages from stdin and replays each accepted one. Only a
// pair agent (other is set) and a primary with the messenger
// get the peer channel and its rules.
func claudeArgv(self, other *Participant, key string, resume bool, tools processTools) []string {
	return claudeArgvAs(self, other, key, resume, tools, forProcess)
}

// claudeArgvAs is claudeArgv as view renders it.
func claudeArgvAs(self, other *Participant, key string, resume bool, tools processTools, view startView) []string {
	args := []string{claudeLauncher, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--replay-user-messages", "--dangerously-skip-permissions", "--model", self.Spec.Model, "--effort", self.Spec.Effort}
	if resume {
		args = append(args, "--resume", self.ConversationID)
	} else {
		args = append(args, "--session-id", self.ConversationID)
	}
	if !tools.channel(other != nil) {
		return args
	}
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{peerServerName: view.server(map[string]any{
		"type": "stdio", "command": peerServerNode, "args": []string{peerServerEntry},
	}, peerServerEnvironment(self.Role, key, other != nil, tools))}})
	args = append(args, "--mcp-config", string(mcp), "--append-system-prompt", view.instructions(startInstructions(self, other, tools)))
	if self.Role == Peer {
		args = append(args, append([]string{"--disallowedTools"}, claudeReadOnlyTools...)...)
	}
	return args
}

type claudeUserMessage struct {
	Type    string `json:"type"`
	Message struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	ParentToolUseID *string        `json:"parent_tool_use_id"`
	SessionID       string         `json:"session_id"`
	UUID            string         `json:"uuid"`
	Origin          map[string]any `json:"origin,omitempty"`
	ClientComposed  bool           `json:"client_composed,omitempty"`
	// Priority "next" enters the running turn after its running tool.
	Priority string `json:"priority,omitempty"`
}

// claudeInput builds one stdin line (a notice: no priority). A peer message
// carries no origin and no isSynthetic; client_composed keeps "/command" and
// "@path" in its text literal. User input is marked as human input.
func claudeInput(conversationID, messageID, text string, fromPeer bool) []byte {
	return claudeInputWith(conversationID, messageID, text, fromPeer, "")
}

// claudeInputWith is claudeInput with a delivery priority ("" for none).
func claudeInputWith(conversationID, messageID, text string, fromPeer bool, priority string) []byte {
	var message claudeUserMessage
	message.Type = "user"
	message.Message.Role = "user"
	message.Message.Content = append(message.Message.Content, struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{"text", text})
	message.SessionID = conversationID
	message.UUID = messageID
	if fromPeer {
		message.ClientComposed = true
	} else {
		message.Origin = map[string]any{"kind": "human"}
	}
	message.Priority = priority
	encoded, _ := json.Marshal(message)
	return append(encoded, '\n')
}

type claudeRow struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	// CommandUUID and State: a command_lifecycle row about a stdin message.
	CommandUUID string          `json:"command_uuid"`
	State       string          `json:"state"`
	SessionID   string          `json:"session_id"`
	Parent      *string         `json:"parent_tool_use_id"`
	UUID        string          `json:"uuid"`
	IsError     bool            `json:"is_error"`
	Result      string          `json:"result"`
	Errors      []string        `json:"errors"`
	Message     json.RawMessage `json:"message"`
	Timestamp   string          `json:"timestamp"`
	// Model is the model an init row reports the turn runs with.
	Model string `json:"model"`
	// MessageIDs are the stdin messages of the row's turn (init and result).
	MessageIDs []string `json:"user_message_uuids"`
	DurationMS *int64   `json:"duration_ms"`
	// ModelUsage is the result's own usage per model; TotalCostUSD is the
	// running cost of the process, not the turn's: it only tells whether an
	// empty ModelUsage cost anything (usage_claude.go).
	ModelUsage map[string]struct {
		CostUSD *float64 `json:"costUSD"`
	} `json:"model_usage_since_last_result"`
	TotalCostUSD *float64        `json:"total_cost_usd"`
	Usage        *claudeUsage    `json:"usage"`
	TaskID       string          `json:"task_id"`
	Description  string          `json:"description"`
	Backgrounded bool            `json:"is_backgrounded"`
	Patch        json.RawMessage `json:"patch"`
	// CompactMetadata: a compact_boundary row's compaction; LocalCommand: a
	// result of a command the CLI ran itself.
	CompactMetadata *struct {
		Trigger    string `json:"trigger"`
		PreTokens  *int64 `json:"pre_tokens"`
		PostTokens *int64 `json:"post_tokens"`
	} `json:"compact_metadata"`
	LocalCommand string `json:"local_command"`
	// The full-content fields: the row-level result of a tool
	// (tool_use_result), a subagent row's identity, a task row's fields.
	ToolUseResult   json.RawMessage `json:"tool_use_result"`
	AgentID         string          `json:"agent_id"`
	SubagentType    string          `json:"subagent_type"`
	TaskDescription string          `json:"task_description"`
	TaskType        string          `json:"task_type"`
	RunID           string          `json:"run_id"`
	ToolUseID       string          `json:"tool_use_id"`
	Prompt          *string         `json:"prompt"`
	Status          string          `json:"status"`
	Summary         *string         `json:"summary"`
	OutputFile      string          `json:"output_file"`
	LastToolName    string          `json:"last_tool_name"`
	SpawnDepth      *int64          `json:"spawn_depth"`
	TaskUsage       json.RawMessage `json:"-"`
	// Response: a control_response row's answer.
	Response *struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
		Response  struct {
			Turn string `json:"turn"`
		} `json:"response"`
	} `json:"response"`
}

// claudeMissingSession is the error of a --resume whose session does not
// exist (protocol probe): the CLI answers it with this result row before
// any turn and exits 1.
const claudeMissingSession = "No conversation found with session ID: "

// resumeFailed reports that exact row.
func (row claudeRow) resumeFailed() bool {
	return row.Subtype == "error_during_execution" && row.IsError && row.SessionID != "" &&
		len(row.Errors) == 1 && row.Errors[0] == claudeMissingSession+row.SessionID
}

type claudeUsage struct {
	InputTokens         *int64 `json:"input_tokens"`
	OutputTokens        *int64 `json:"output_tokens"`
	CacheReadTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_input_tokens"`
}

// resultCost is the cost of one result: the sum of its per-model costs
// since the previous result. Unknown (nil) when Claude reports none, or a
// model without its cost.
func (row claudeRow) resultCost() *float64 {
	if len(row.ModelUsage) == 0 {
		return nil
	}
	total := 0.0
	for _, usage := range row.ModelUsage {
		if usage.CostUSD == nil {
			return nil
		}
		total += *usage.CostUSD
	}
	return &total
}

// usage keeps only the figures Claude reported.
func (u *claudeUsage) usage(cost *float64) map[string]any {
	values := map[string]any{}
	if u != nil {
		for name, value := range map[string]*int64{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens,
			"cached_input_tokens": u.CacheReadTokens, "cache_creation_input_tokens": u.CacheCreationTokens} {
			if value != nil {
				values[name] = *value
			}
		}
	}
	if cost != nil {
		values["cost_usd"] = *cost
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  json.RawMessage `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// parseClaude turns one stream-json stdout line into observations. A turn
// opens with a system/init row (its uuid is the turn ID, stable across
// replays) and ends with the result row. Rows of a subagent stay inside it.
func parseClaude(line []byte) []observation {
	var row claudeRow
	if json.Unmarshal(line, &row) != nil {
		return nil
	}
	if row.Type == claudeLimitRow {
		return parseClaudeLimits(line)
	}
	if row.Type == "system" {
		// A task row's usage is its own figures, kept as sent.
		var raw struct {
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(line, &raw) == nil {
			row.TaskUsage = raw.Usage
		}
	}
	observations := claudeRowObservations(row)
	for index := range observations {
		observations[index].source = row.SessionID
	}
	return observations
}

func claudeRowObservations(row claudeRow) []observation {
	at := stamp(row.Timestamp)
	switch row.Type {
	case "system":
		return claudeSystem(row)
	case "control_response":
		if row.Response == nil || row.Response.RequestID == "" || len(row.Response.RequestID) > idLimit {
			return nil
		}
		return []observation{{kind: obsControl, control: &controlObservation{RequestID: row.Response.RequestID, Subtype: bounded(row.Response.Subtype, nameLimit),
			Turn: bounded(row.Response.Response.Turn, nameLimit), Error: bounded(row.Response.Error, failureTextLimit)}}}
	case "assistant":
		if row.Parent != nil && *row.Parent != "" {
			// A subagent's row: history of its own, never the participant's
			// turn or tools.
			return claudeSubagentRows(row, at)
		}
		var observations []observation
		for index, block := range claudeContent(row.Message) {
			switch block.Type {
			case "thinking":
				var text string
				if strings.TrimSpace(row.UUID) != "" && json.Unmarshal(block.Thinking, &text) == nil && strings.TrimSpace(text) != "" {
					observations = append(observations, observation{kind: obsReasoning, text: text, itemID: row.UUID + ":" + strconv.Itoa(index)})
				}
			case "text":
				if strings.TrimSpace(block.Text) != "" {
					observations = append(observations, observation{kind: obsText, text: block.Text})
				}
			case "tool_use":
				observations = append(observations, observation{kind: obsTool, tool: claudeToolStart(block, at)})
			}
		}
		return observations
	case "user":
		// A replayed stdin message carries the caller's uuid: that is the
		// delivered receipt. Tool results arrive as user rows too.
		observations := []observation{{kind: obsDelivered, messageID: row.UUID}}
		if row.Parent != nil && *row.Parent != "" {
			return append(observations, claudeSubagentRows(row, at)...)
		}
		blocks := claudeContent(row.Message)
		results := 0
		for _, block := range blocks {
			if block.Type == "tool_result" {
				results++
			}
		}
		for _, block := range blocks {
			if block.Type == "tool_result" {
				tool := claudeToolEnd(block, at)
				if results == 1 && len(row.ToolUseResult) > 0 {
					// The row's own account of its only tool result.
					tool.Extra = withExtra(tool.Extra, "result_json", string(row.ToolUseResult))
				}
				observations = append(observations, observation{kind: obsTool, tool: tool})
			}
		}
		return observations
	case "command_lifecycle":
		if row.State == "queued" && row.CommandUUID != "" {
			return []observation{{kind: obsReceived, messageID: row.CommandUUID}}
		}
		return nil
	case "result":
		if row.resumeFailed() {
			return []observation{{kind: obsResumeFailed}}
		}
		turn := &turnObservation{Status: "completed", DurationMS: row.DurationMS, MessageIDs: row.MessageIDs, Usage: row.Usage.usage(row.resultCost()),
			LocalCommand: row.LocalCommand, costEmpty: row.ModelUsage != nil && len(row.ModelUsage) == 0, runningCost: row.TotalCostUSD}
		if row.LocalCommand != "" {
			turn.Result = row.Result
		}
		failure := ""
		if row.IsError || row.Subtype != "success" {
			turn.Status = "failed"
			if row.Subtype == "error_during_execution" {
				turn.Status = "interrupted"
			}
			if turn.Result == "" {
				failure = row.Result
				if failure == "" {
					failure = strings.Join(row.Errors, "; ")
				}
				if failure == "" {
					failure = "turn failed"
				}
			}
		}
		return []observation{{kind: obsTurnCompleted, failure: failure, turn: turn}}
	}
	return nil
}

// claudeSystem reads the system rows: the session and turn start (init) and
// background tasks, which outlive their turn.
func claudeSystem(row claudeRow) []observation {
	switch row.Subtype {
	case "init":
		var observations []observation
		if row.SessionID != "" {
			observations = append(observations, observation{kind: obsConversation, conversationID: row.SessionID, model: row.Model})
		}
		if row.UUID != "" {
			kind := turnUser
			if len(row.MessageIDs) == 0 {
				kind = turnBackground
			}
			observations = append(observations, observation{kind: obsTurnStarted, turnID: row.UUID, turn: &turnObservation{Kind: kind, MessageIDs: row.MessageIDs}})
		}
		return observations
	case "task_started":
		var observations []observation
		if row.Backgrounded && row.TaskID != "" {
			observations = append(observations, observation{kind: obsBackground, background: &backgroundObservation{TaskID: row.TaskID, Phase: "started", Description: row.Description}})
		}
		return append(observations, claudeTaskRow(row, "task_started")...)
	case "task_progress":
		return claudeTaskRow(row, "task_progress")
	case "task_updated":
		var patch struct {
			Backgrounded *bool `json:"is_backgrounded"`
		}
		var observations []observation
		if row.TaskID != "" && json.Unmarshal(row.Patch, &patch) == nil && patch.Backgrounded != nil && *patch.Backgrounded {
			observations = append(observations, observation{kind: obsBackground, background: &backgroundObservation{TaskID: row.TaskID, Phase: "started"}})
		}
		return append(observations, claudeTaskRow(row, "task_updated")...)
	case "task_notification":
		var observations []observation
		if row.TaskID != "" {
			observations = append(observations, observation{kind: obsBackground, background: &backgroundObservation{TaskID: row.TaskID, Phase: "completed"}})
		}
		return append(observations, claudeTaskRow(row, "task_ended")...)
	case "compact_boundary":
		if m := row.CompactMetadata; m != nil && row.UUID != "" && (m.Trigger == "auto" || m.Trigger == "manual") {
			return []observation{{kind: obsCompact, compact: &compactObservation{OccurrenceID: row.UUID, Trigger: m.Trigger,
				BeforeTokens: m.PreTokens, AfterTokens: m.PostTokens, Phase: compactCompleted, Stdout: true}}}
		}
	}
	return nil
}

func claudeContent(raw json.RawMessage) []claudeBlock {
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return nil
	}
	var blocks []claudeBlock
	if json.Unmarshal(message.Content, &blocks) == nil {
		return blocks
	}
	var text string
	if json.Unmarshal(message.Content, &text) == nil {
		return []claudeBlock{{Type: "text", Text: text}}
	}
	return nil
}

// claudeToolInput is the input field a tool's short view shows: its most
// telling field (a command, a path, a pattern...), else the whole input as
// JSON. It is not cut: the short view bounds it.
func claudeToolInput(name string, raw json.RawMessage) string {
	var input map[string]any
	if json.Unmarshal(raw, &input) != nil {
		return ""
	}
	for _, key := range []string{"command", "file_path", "notebook_path", "pattern", "url", "query", "description", "text"} {
		if value, ok := input[key].(string); ok && value != "" {
			return value
		}
	}
	encoded, _ := json.Marshal(input)
	return string(encoded)
}

// claudeToolOutput is the text of a tool result: a string, or its text
// blocks joined by newlines (nil: no content). It is not cut.
func claudeToolOutput(raw json.RawMessage) *string {
	var text *string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	joined := strings.Join(parts, "\n")
	return &joined
}

// claudeToolStart is a tool_use block: its short-view input and, whole,
// every field of the input the CLI sent (arguments_json).
func claudeToolStart(block claudeBlock, at *time.Time) *toolObservation {
	tool := &toolObservation{ID: block.ID, Name: block.Name, Phase: "started", StartedAt: at}
	if block.Name == "mcp__"+peerServerName+"__"+chatFileTool {
		return tool
	}
	tool.Input = claudeToolInput(block.Name, block.Input)
	if len(block.Input) > 0 {
		tool.Extra = withExtra(tool.Extra, "arguments_json", string(block.Input))
	}
	return tool
}

// claudeToolEnd is a tool_result block. A result that is not only text (an
// image block) keeps its content as JSON too (content_json).
func claudeToolEnd(block claudeBlock, at *time.Time) *toolObservation {
	tool := &toolObservation{ID: block.ToolUseID, Phase: "completed", IsError: block.IsError, CompletedAt: at}
	tool.output(claudeToolOutput(block.Content))
	var blocks []claudeBlock
	if json.Unmarshal(block.Content, &blocks) == nil && slices.ContainsFunc(blocks, func(b claudeBlock) bool { return b.Type != "text" }) {
		tool.Extra = withExtra(tool.Extra, "content_json", string(block.Content))
	}
	return tool
}

// withExtra adds one full-only field to a tool's extras.
func withExtra(extra map[string]string, key, value string) map[string]string {
	if extra == nil {
		extra = map[string]string{}
	}
	extra[key] = value
	return extra
}

// claudeSubagentRows records the assistant or user row of a subagent: rows
// of the participant's session that name the tool use of their Agent call
// (parent_tool_use_id) and the subagent (agent_id) themselves.
func claudeSubagentRows(row claudeRow, at *time.Time) []observation {
	identity := map[string]any{"parent_tool_use_id": *row.Parent}
	for key, value := range map[string]string{"agent_id": row.AgentID, "subagent_type": row.SubagentType, "task_description": row.TaskDescription, "uuid": row.UUID} {
		if value != "" {
			identity[key] = value
		}
	}
	record := func(kind string, fields map[string]any) observation {
		data := maps.Clone(identity)
		maps.Copy(data, fields)
		return observation{kind: obsSubagent, subagent: &subagentObservation{Kind: kind, Data: data}}
	}
	var observations []observation
	for _, block := range claudeContent(row.Message) {
		switch {
		case block.Type == "text" && row.Type == "assistant":
			observations = append(observations, record("text", map[string]any{"text": block.Text}))
		case block.Type == "text":
			observations = append(observations, record("input", map[string]any{"text": block.Text}))
		case block.Type == "tool_use":
			observations = append(observations, record("tool", toolEventData(claudeToolStart(block, at))))
		case block.Type == "tool_result":
			observations = append(observations, record("tool", toolEventData(claudeToolEnd(block, at))))
		}
	}
	return observations
}

// claudeTaskRow records a system task row as subagent work: the task names
// itself a subagent (task_started of a local_agent, a subagent_type) or a
// stored link tells (task_updated and task_notification name only the task).
func claudeTaskRow(row claudeRow, kind string) []observation {
	if row.TaskID == "" {
		return nil
	}
	data := map[string]any{"task_id": row.TaskID}
	for key, value := range map[string]string{"run_id": row.RunID, "tool_use_id": row.ToolUseID, "description": row.Description, "subagent_type": row.SubagentType,
		"task_type": row.TaskType, "status": row.Status, "output_file": row.OutputFile, "last_tool_name": row.LastToolName} {
		if value != "" {
			data[key] = value
		}
	}
	if row.Prompt != nil {
		data["prompt"] = *row.Prompt
	}
	if row.Summary != nil {
		data["summary"] = *row.Summary
	}
	if row.SpawnDepth != nil {
		data["spawn_depth"] = *row.SpawnDepth
	}
	if kind == "task_started" {
		data["is_backgrounded"] = row.Backgrounded
	}
	for key, raw := range map[string]json.RawMessage{"usage_json": row.TaskUsage, "patch_json": row.Patch} {
		if len(raw) > 0 {
			data[key] = string(raw)
		}
	}
	agent := row.TaskType == "local_agent" || row.SubagentType != ""
	return []observation{{kind: obsSubagent, subagent: &subagentObservation{Kind: kind, Data: data, TaskID: row.TaskID, AgentTask: agent}}}
}
