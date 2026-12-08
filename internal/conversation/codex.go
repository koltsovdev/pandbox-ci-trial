package conversation

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Codex runs as `codex app-server --listen stdio://`: newline-delimited
// JSON-RPC on the live execution's stdin/stdout. V1 is its only client.
// Goals are off: an active goal starts turns of its own, which V1 does not
// handle in this version; with features.goals=false the CLI offers no goal
// tool and a stored active goal starts nothing after a resume (probe
// goal_resume_and_disabled, codex 0.166.0).
var codexArgv = []string{
	"codex", "app-server", "--listen", "stdio://",
	"-c", "features.goals=false",
	"-c", "tools.update_plan.enabled=true",
}

const codexPeerServer = "pandbox_peer"

func codexRequest(id int64, method string, params any) []byte {
	encoded, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	return append(encoded, '\n')
}

func codexNotification(method string) []byte {
	encoded, _ := json.Marshal(map[string]any{"method": method})
	return append(encoded, '\n')
}

func codexResponseError(id json.RawMessage, message string) []byte {
	encoded, _ := json.Marshal(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": message}})
	return append(encoded, '\n')
}

func codexInitialize() map[string]any {
	return map[string]any{"clientInfo": map[string]any{"name": "pandbox-pair", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}}
}

// codexThreadParams configures the thread for thread/start and thread/resume.
// The primary keeps the sandbox's ordinary Codex settings (config.toml from
// provisioning). The peer keeps the workspace's tools, network and API relay
// included, like a Claude peer under --dangerously-skip-permissions: its
// read-only role is defined by the pair instructions, not by an OS sandbox.
// Nobody can answer an approval prompt in a live
// conversation, so approvals are never requested. Only a pair agent (other is
// set) and a primary with the messenger get the peer channel and
// its rules.
func codexThreadParams(self, other *Participant, key string, tools processTools) map[string]any {
	return codexThreadParamsAs(self, other, key, tools, forProcess)
}

// codexThreadParamsAs is codexThreadParams as view renders it.
func codexThreadParamsAs(self, other *Participant, key string, tools processTools, view startView) map[string]any {
	config := map[string]any{"model_reasoning_effort": self.Spec.Effort}
	params := map[string]any{
		"cwd":            "/workspace/repo",
		"model":          self.Spec.Model,
		"approvalPolicy": "never",
		"config":         config,
	}
	if tools.channel(other != nil) {
		params["developerInstructions"] = view.instructions(startInstructions(self, other, tools))
		// Codex passes only explicitly listed variables to MCP servers.
		config["mcp_servers"] = map[string]any{codexPeerServer: view.server(map[string]any{
			"command": peerServerNode, "args": []string{peerServerEntry},
			"default_tools_approval_mode": "approve",
		}, peerServerEnvironment(self.Role, key, other != nil, tools))}
	}
	if self.Role == Peer {
		params["sandbox"] = "danger-full-access"
	}
	if self.Spec.ServiceTier != "" {
		// Like `codex exec -c service_tier=…`; absent keeps the provider default.
		params["serviceTier"] = self.Spec.ServiceTier
	}
	if self.ConversationID != "" {
		params["threadId"] = self.ConversationID
		// The answer then carries the thread without its turns. V1 reads only
		// the thread ID and settings; Codex restores the history to the model
		// itself. With the turns, the answer can exceed lineLimit and become
		// an output gap. A reply matched to the pending resume fails the
		// handshake immediately; otherwise the handshake can still time out.
		params["excludeTurns"] = true
	}
	return params
}

// codexTextInput keeps the text literal: no text elements, mentions or skills,
// so "/…", "@path" and "$name" in a peer message stay plain text.
func codexTextInput(text string) []map[string]any {
	return []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
}

func codexTurnStart(threadID, messageID, text string) map[string]any {
	return map[string]any{"threadId": threadID, "input": codexTextInput(text), "clientUserMessageId": messageID}
}

func codexTurnSteer(threadID, turnID, messageID, text string) map[string]any {
	return map[string]any{"threadId": threadID, "expectedTurnId": turnID, "input": codexTextInput(text), "clientUserMessageId": messageID}
}

func rpcID(raw json.RawMessage) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return value, err == nil
}

// A successful app-server reply starts with id and result. An error may
// put its id after the body. An unfinished row without a visible reply
// envelope and numeric id cannot be matched to a pending request.
var codexReplyPrefix = regexp.MustCompile(`^[ \t\r]*\{[ \t\r]*"id"[ \t\r]*:[ \t\r]*[1-9][0-9]{0,18}[ \t\r]*,[ \t\r]*"(?:result|error)"[ \t\r]*:[ \t\r]*\{`)

// codexReplyMember can hold a request ID. Other values are skipped without
// decoding or retaining the body of an oversized reply.
type codexReplyMember int64

func (m *codexReplyMember) UnmarshalJSON(data []byte) error {
	if len(data) <= 19 {
		id, _ := rpcID(data)
		*m = codexReplyMember(id)
	}
	return nil
}

func oversizedCodexReplyID(line []byte, complete bool) (int64, bool) {
	// Check all visible top-level members in order, skipping nested values.
	// The object may already be complete even if its newline has not arrived.
	decoder := json.NewDecoder(bytes.NewReader(line))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return 0, false
	}
	var id int64
	var reply bool
	truncated := func(err error) (int64, bool) {
		return id, !complete && reply && id > 0 && (err == io.EOF || err == io.ErrUnexpectedEOF) &&
			codexReplyPrefix.Match(line)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return truncated(err)
		}
		switch key {
		case "method":
			return 0, false
		case "result", "error":
			if reply {
				return 0, false
			}
			reply = true
		case "id":
			if id != 0 {
				return 0, false
			}
		}
		var member codexReplyMember
		if err := decoder.Decode(&member); err != nil {
			return truncated(err)
		}
		if key == "id" {
			id = int64(member)
			if id <= 0 {
				return 0, false
			}
		}
	}
	end, err := decoder.Token()
	if err != nil {
		return truncated(err)
	}
	return id, end == json.Delim('}') && len(bytes.Trim(line[decoder.InputOffset():], " \t\r\n")) == 0 && id > 0 && reply
}

type codexItem struct {
	StartedAtMS      *int64          `json:"startedAtMs"`
	CompletedAtMS    *int64          `json:"completedAtMs"`
	DurationMS       *int64          `json:"durationMs"`
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Summary          []string        `json:"summary"`
	Text             string          `json:"text"`
	Command          *string         `json:"command"`
	AggregatedOutput *string         `json:"aggregatedOutput"`
	ExitCode         *int            `json:"exitCode"`
	Status           string          `json:"status"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Arguments        json.RawMessage `json:"arguments"`
	Result           json.RawMessage `json:"result"`
	Error            *codexMessage   `json:"error"`
	Changes          json.RawMessage `json:"changes"`
	Query            *string         `json:"query"`
	Success          *bool           `json:"success"`
	// Full-content fields, kept as the CLI sent them.
	Cwd            *string         `json:"cwd"`
	CommandActions json.RawMessage `json:"commandActions"`
	ContentItems   json.RawMessage `json:"contentItems"`
	Namespace      json.RawMessage `json:"namespace"`
	// A collabAgentToolCall: a call of the multi-agent tools.
	SenderThreadID    string          `json:"senderThreadId"`
	ReceiverThreadIDs []string        `json:"receiverThreadIds"`
	Prompt            *string         `json:"prompt"`
	Model             *string         `json:"model"`
	ReasoningEffort   *string         `json:"reasoningEffort"`
	AgentsStates      json.RawMessage `json:"agentsStates"`
}

// parseCodex turns one app-server stdout line into observations.
func parseCodex(line []byte) []observation {
	var message rpcMessage
	if json.Unmarshal(line, &message) != nil {
		return nil
	}
	if message.Method == "" {
		if len(message.ID) > 0 {
			return []observation{{kind: obsRPC, rpc: &message}}
		}
		return nil
	}
	if len(message.ID) > 0 {
		return []observation{{kind: obsServerRequest, rpc: &message}}
	}
	if message.Method == "turn/plan/updated" {
		return parseCodexPlan(message.Params)
	}
	var params codexParams
	if err := json.Unmarshal(message.Params, &params); err != nil && params.Item.Type == "reasoning" {
		return nil
	}
	observations := params.observations(message.Method)
	for index := range observations {
		if observations[index].source == "" {
			observations[index].source = params.ThreadID
		}
	}
	return observations
}

type codexMessage struct {
	Message string `json:"message"`
}

// codexParams are the notification fields V1 reads.
type codexParams struct {
	ThreadID string `json:"threadId"`
	// TurnID names the turn of an item notification: an item of an earlier
	// turn (a background terminal) can end while a later turn runs.
	TurnID string `json:"turnId"`
	Turn   struct {
		ID          string        `json:"id"`
		Status      string        `json:"status"`
		StartedAt   *int64        `json:"startedAt"`
		CompletedAt *int64        `json:"completedAt"`
		DurationMS  *int64        `json:"durationMs"`
		Error       *codexMessage `json:"error"`
	} `json:"turn"`
	Item       codexItem     `json:"item"`
	Error      *codexMessage `json:"error"`
	WillRetry  bool          `json:"willRetry"`
	TokenUsage *struct {
		Last struct {
			TotalTokens int64 `json:"totalTokens"`
		} `json:"last"`
		// Total is the thread's running sum (see observeUsage).
		Total              *codexTokenBreakdown `json:"total"`
		ModelContextWindow *int64               `json:"modelContextWindow"`
	} `json:"tokenUsage"`
	// Thread is the thread a thread/started notification opened.
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
}

// codexTokenBreakdown is one token usage figure of Codex; a missing field
// is unreported.
type codexTokenBreakdown struct {
	InputTokens           *int64 `json:"inputTokens"`
	CachedInputTokens     *int64 `json:"cachedInputTokens"`
	OutputTokens          *int64 `json:"outputTokens"`
	ReasoningOutputTokens *int64 `json:"reasoningOutputTokens"`
}

func (p codexParams) observations(method string) []observation {
	switch method {
	case "turn/started":
		return []observation{{kind: obsTurnStarted, turnID: p.Turn.ID, turn: &turnObservation{Kind: turnUser, StartedAt: seconds(p.Turn.StartedAt)}}}
	case "turn/completed":
		turn := &turnObservation{Status: "completed", StartedAt: seconds(p.Turn.StartedAt), CompletedAt: seconds(p.Turn.CompletedAt), DurationMS: p.Turn.DurationMS}
		failure := ""
		switch p.Turn.Status {
		case "failed":
			turn.Status, failure = "failed", "turn failed"
			if p.Turn.Error != nil && p.Turn.Error.Message != "" {
				failure = p.Turn.Error.Message
			}
		case "interrupted":
			turn.Status, failure = "interrupted", "turn interrupted"
		}
		return []observation{{kind: obsTurnCompleted, turnID: p.Turn.ID, failure: failure, turn: turn}}
	case "item/started":
		if p.Item.Type == "contextCompaction" && p.Item.ID != "" {
			return []observation{{kind: obsCompact, compact: p.compaction(compactStarted)}}
		}
		if p.Item.Type == "collabAgentToolCall" {
			return []observation{codexCollab(p.Item, "started", p.TurnID)}
		}
		if tool := codexTool(p.Item, "started"); tool != nil {
			return []observation{{kind: obsTool, tool: tool, turnID: p.TurnID}}
		}
	case "thread/started":
		// A new thread: its running token sum starts at zero. Its source is
		// the thread it opened, so a child thread's is not the participant's.
		if p.Thread.ID != "" {
			return []observation{{kind: obsUsage, usage: &usageObservation{threadStarted: true}, source: p.Thread.ID}}
		}
	case "thread/tokenUsage/updated":
		if p.TokenUsage != nil {
			var observations []observation
			if context := codexContext(p.TokenUsage.Last.TotalTokens, p.TokenUsage.ModelContextWindow); context != nil {
				observations = append(observations, observation{kind: obsContext, context: context})
			}
			if p.TokenUsage.Total != nil {
				observations = append(observations, observation{kind: obsUsage, turnID: p.TurnID, usage: &usageObservation{total: codexUsageTotal(p.TokenUsage.Total)}})
			}
			return observations
		}
	case "item/completed":
		if p.Item.Type == "reasoning" {
			parts := slices.DeleteFunc(p.Item.Summary, func(part string) bool { return strings.TrimSpace(part) == "" })
			if len(parts) == 0 || strings.TrimSpace(p.Item.ID) == "" || p.TurnID == "" {
				return nil
			}
			return []observation{{kind: obsReasoning, text: strings.Join(parts, "\n\n"), itemID: p.Item.ID, turnID: p.TurnID}}
		}
		if p.Item.Type == "contextCompaction" && p.Item.ID != "" {
			return []observation{{kind: obsCompact, compact: p.compaction(compactCompleted)}}
		}
		if p.Item.Type == "agentMessage" {
			if strings.TrimSpace(p.Item.Text) == "" {
				return nil
			}
			return []observation{{kind: obsText, text: p.Item.Text, turnID: p.TurnID}}
		}
		if p.Item.Type == "collabAgentToolCall" {
			return []observation{codexCollab(p.Item, "completed", p.TurnID)}
		}
		if tool := codexTool(p.Item, "completed"); tool != nil {
			return []observation{{kind: obsTool, tool: tool, turnID: p.TurnID}}
		}
	case "error":
		if p.Error != nil && !p.WillRetry {
			return []observation{{kind: obsWarning, failure: p.Error.Message}}
		}
	}
	return nil
}

// compaction is a contextCompaction item of the turn it names. Codex
// reports no trigger: it is auto unless the item is the compact
// operation's (observeCompact).
func (p codexParams) compaction(phase string) *compactObservation {
	return &compactObservation{OccurrenceID: p.Item.ID, Trigger: "auto", Phase: phase, TurnID: p.TurnID,
		StartedAt: millis(p.Item.StartedAtMS), CompletedAt: millis(p.Item.CompletedAtMS)}
}

func codexTool(item codexItem, phase string) *toolObservation {
	tool := &toolObservation{ID: item.ID, Phase: phase, StartedAt: millis(item.StartedAtMS)}
	if phase == "completed" {
		tool.CompletedAt, tool.DurationMS = millis(item.CompletedAtMS), item.DurationMS
		if item.Type == "commandExecution" {
			tool.ExitCode = item.ExitCode
		}
	}
	raw := func(key string, value json.RawMessage) {
		if len(value) > 0 {
			tool.Extra = withExtra(tool.Extra, key, string(value))
		}
	}
	switch item.Type {
	case "commandExecution":
		tool.Name = "shell"
		tool.input(item.Command)
		if item.Cwd != nil {
			tool.Extra = withExtra(tool.Extra, "cwd", *item.Cwd)
		}
		raw("command_actions_json", item.CommandActions)
		if phase == "completed" {
			tool.output(item.AggregatedOutput)
			tool.IsError = item.Status == "failed" || (item.ExitCode != nil && *item.ExitCode != 0)
		}
	case "fileChange":
		var changes []struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(item.Changes, &changes)
		paths := make([]string, 0, len(changes))
		for _, change := range changes {
			paths = append(paths, change.Path)
		}
		tool.Name, tool.Input = "file_change", strings.Join(paths, ", ")
		raw("changes_json", item.Changes)
		tool.IsError = phase == "completed" && item.Status == "failed"
	case "mcpToolCall":
		tool.Name = item.Server + "." + item.Tool
		if item.Server != codexPeerServer || item.Tool != chatFileTool {
			tool.Input = string(item.Arguments)
		}
		if phase == "completed" {
			raw("result_json", item.Result)
			if item.Error != nil {
				tool.IsError = true
				tool.output(&item.Error.Message)
			} else {
				tool.Output = mcpResultText(item.Result)
			}
		}
	case "dynamicToolCall":
		tool.Name, tool.Input = item.Tool, string(item.Arguments)
		raw("namespace_json", item.Namespace)
		raw("content_items_json", item.ContentItems)
		tool.IsError = phase == "completed" && item.Success != nil && !*item.Success
	case "webSearch":
		tool.Name = "web_search"
		tool.input(item.Query)
	default:
		return nil
	}
	return tool
}

// codexCollab is a collabAgentToolCall item: a call of the multi-agent
// tools, recorded as subagent work. Its spawnAgent names the threads it
// created (their parent is the calling thread); a resumeAgent proves the
// threads it resumes belong to the participant, not their parent; any
// other call only names threads (in its data). An empty thread ID links
// nothing.
func codexCollab(item codexItem, phase, turnID string) observation {
	data := map[string]any{"tool_id": item.ID, "phase": phase}
	for key, value := range map[string]string{"tool": item.Tool, "status": item.Status, "sender_thread_id": item.SenderThreadID} {
		if value != "" {
			data[key] = value
		}
	}
	for key, value := range map[string]*string{"prompt": item.Prompt, "model": item.Model, "reasoning_effort": item.ReasoningEffort} {
		if value != nil {
			data[key] = *value
		}
	}
	if item.ReceiverThreadIDs != nil {
		data["receiver_thread_ids"] = slices.Clone(item.ReceiverThreadIDs)
	}
	if len(item.AgentsStates) > 0 {
		data["agents_states_json"] = string(item.AgentsStates)
	}
	for name, value := range map[string]*time.Time{"started_at": millis(item.StartedAtMS), "completed_at": millis(item.CompletedAtMS)} {
		if value != nil {
			data[name] = *value
		}
	}
	sub := &subagentObservation{Kind: "call", Data: data}
	threads := slices.DeleteFunc(slices.Clone(item.ReceiverThreadIDs), func(id string) bool { return id == "" })
	switch item.Tool {
	case "spawnAgent":
		sub.Spawned = threads
	case "resumeAgent":
		sub.Resumed = threads
	}
	return observation{kind: obsSubagent, subagent: sub, turnID: turnID}
}

func mcpResultText(raw json.RawMessage) string {
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return ""
	}
	parts := make([]string, 0, len(result.Content))
	for _, content := range result.Content {
		if content.Type == "text" {
			parts = append(parts, content.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// JSON-RPC error codes of the Codex app-server refusals (protocol probes).
const (
	codexInvalidRequest = -32600
	codexInternalError  = -32603
)

var (
	// codexTurnMismatch: "expected active turn id `X` but found `Y`"
	// (codex-steer-mid-turn).
	codexTurnMismatch = regexp.MustCompile("^expected active turn id `([^`\\s]+)` but found `([^`\\s]+)`$")
	// codexStartNotSteerable: a turn/start during a compaction
	// (codex-compact).
	codexStartNotSteerable = regexp.MustCompile(`^failed to submit turn input: ActiveTurnNotSteerable \{ turn_kind: ([A-Za-z]+) \}$`)
)

// noActiveTurn: a steer refused because no turn runs (exactly as probed).
func noActiveTurn(refusal *rpcError) bool {
	return refusal.Code == codexInvalidRequest && refusal.Message == "no active turn to steer"
}

// activeTurnMismatch is the active turn a steer refusal names when it is a
// mismatch with exactly the turn the steer expected.
func activeTurnMismatch(refusal *rpcError, expected string) (string, bool) {
	if refusal.Code != codexInvalidRequest {
		return "", false
	}
	match := codexTurnMismatch.FindStringSubmatch(refusal.Message)
	if match == nil || match[1] != expected || match[2] == expected || len(match[2]) > idLimit {
		return "", false
	}
	return match[2], true
}

// notSteerable is the kind of the running turn that takes no input
// (ActiveTurnNotSteerable) in the exact form the probes showed: on a
// turn/steer a -32600 with the structured codexErrorInfo, on a turn/start a
// -32603 with the error's text. Empty for any other refusal.
func notSteerable(method string, refusal *rpcError) string {
	switch {
	case method == "turn/steer" && refusal.Code == codexInvalidRequest:
		var data struct {
			Info struct {
				NotSteerable *struct {
					TurnKind string `json:"turnKind"`
				} `json:"activeTurnNotSteerable"`
			} `json:"codexErrorInfo"`
		}
		if json.Unmarshal(refusal.Data, &data) == nil && data.Info.NotSteerable != nil && data.Info.NotSteerable.TurnKind != "" {
			return bounded(data.Info.NotSteerable.TurnKind, nameLimit)
		}
	case method == "turn/start" && refusal.Code == codexInternalError:
		if match := codexStartNotSteerable.FindStringSubmatch(refusal.Message); match != nil {
			return bounded(strings.ToLower(match[1]), nameLimit)
		}
	}
	return ""
}
