package conversation

import (
	"encoding/json"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

type observationKind int

const (
	obsText observationKind = iota + 1
	obsTool
	obsTurnStarted
	obsTurnCompleted
	obsDelivered
	obsConversation
	obsRPC
	obsServerRequest
	obsWarning
	obsContext
	obsCompact
	obsBackground
	// obsReceived: the provider received a stdin message (Claude
	// command_lifecycle queued); not a delivery.
	obsReceived
	// obsResumeFailed: the native conversation the process was to resume
	// does not exist (Claude).
	obsResumeFailed
	// obsUsage: a Codex thread opened, or its running token sum.
	obsUsage
	// obsSubagent: the work of a subagent of the participant as its CLI
	// reported it (a Claude row with a parent tool use or a subagent task row,
	// a Codex collab call): history only, never the participant's turn.
	obsSubagent
	// obsControl: a Claude control response (the answer to a cancel's
	// interrupt).
	obsControl
	// obsLimits: usage of the subscription the process runs on.
	obsLimits
	obsReasoning
	obsPlan
)

// controlObservation is a Claude control_response: the request it answers,
// success or error, and for an interrupt what the CLI did with the turn
// (stopped, spared, idle; "" from a CLI that does not say).
type controlObservation struct {
	RequestID string
	Subtype   string
	Turn      string
	Error     string
}

// observation is one provider-independent fact read from a live process.
type observation struct {
	kind           observationKind
	text           string
	itemID         string
	storageCut     bool
	plan           []PlanItem
	tool           *toolObservation
	turnID         string
	failure        string
	messageID      string
	conversationID string
	// model: the model a Claude init row reports.
	model      string
	rpc        *rpcMessage
	context    *execution.ClaudeContext
	compact    *compactObservation
	limits     []agents.SubscriptionWindow
	turn       *turnObservation
	background *backgroundObservation
	usage      *usageObservation
	subagent   *subagentObservation
	control    *controlObservation
	// child: the stored link of the child thread whose row this is
	// (resolveSubagent); its observations are the child's work.
	child *SubagentLink
	// source is the native conversation (Claude session, Codex thread) the
	// row belongs to, when the row names one; rows of another one (a
	// subagent, a child thread) are not the participant's.
	source string
}

// answer reports an answer to a request of V1's (Codex JSON-RPC).
func (o observation) answer() bool { return o.kind == obsRPC && o.rpc != nil && o.rpc.Method == "" }

// Turn kinds, published in agent.turn.
const (
	turnUser       = "user"       // started by delivered input
	turnBackground = "background" // started by the CLI itself
)

// turnObservation describes a turn start or end with the provider's own
// times and figures; anything the provider does not report stays nil.
type turnObservation struct {
	Kind        string
	Status      string // completion: completed | failed | interrupted | lost | unknown
	StartedAt   *time.Time
	CompletedAt *time.Time
	DurationMS  *int64
	MessageIDs  []string
	Usage       map[string]any
	// LocalCommand and Result: a Claude result of a command the CLI ran
	// itself ("compact"), and its text, the only account of what it did
	// (probes compact_short_history, compact_summary_fails).
	LocalCommand, Result string
	ResultCut            bool
	// costEmpty and runningCost: a Claude result whose per-model report is
	// {} (no cost by itself), and its total_cost_usd, the running cost of
	// the process (usage_claude.go).
	costEmpty   bool
	runningCost *float64
	// concluded: V1 ended the turn itself; no provider reported it.
	concluded bool
}

// backgroundObservation is background work that outlives a turn.
type backgroundObservation struct {
	TaskID, Phase, Description string
}

// compactObservation is one context compaction a process reported. Values
// the provider does not report stay nil.
type compactObservation struct {
	OccurrenceID, Trigger                string
	Threshold, BeforeTokens, AfterTokens *int64
	// Phase is compactCompleted, or compactStarted for a Codex
	// contextCompaction item that started (a compaction that fails never
	// completes its item: probe compact_provider_failure).
	Phase string
	// TurnID is the Codex turn of the item, StartedAt and CompletedAt its
	// times. A Claude compact_boundary names no turn: it belongs to the
	// turn open when it is read.
	TurnID                 string
	StartedAt, CompletedAt *time.Time
	// Stdout: Claude's own compact_boundary row, not the runtime's
	// metadata event about it.
	Stdout bool
}

// Phases of a compaction (compactObservation.Phase).
const (
	compactStarted   = "started"
	compactCompleted = "completed"
)

type toolObservation struct {
	ID, Name, Phase, Input, Output string
	IsError                        bool
	// Extra are the full-only fields of the tool's event as the CLI sent
	// them (key: event field; *_json values are JSON text). The short view
	// never serves them.
	Extra map[string]string
	// Recovered: Input is the short input ActiveTools kept, not what the
	// CLI sent with this observation.
	Recovered bool
	// InputSent, OutputSent: the CLI sent Input or Output itself, possibly
	// empty; the full event keeps an empty one, the short view leaves it out.
	InputSent, OutputSent bool
	// Provider times and figures; nil when the provider does not report them.
	StartedAt, CompletedAt *time.Time
	DurationMS             *int64
	ExitCode               *int
}

// input and output take a field the CLI sent (nil: it sent none).
func (t *toolObservation) input(value *string) {
	if value != nil {
		t.Input, t.InputSent = *value, true
	}
}

func (t *toolObservation) output(value *string) {
	if value != nil {
		t.Output, t.OutputSent = *value, true
	}
}

// subagentObservation is one record of a subagent's work: Kind (text,
// tool, input, task_started, task_progress, task_updated, task_ended, call)
// and the fields the CLI sent, identifiers and content alike.
type subagentObservation struct {
	Kind string
	Data map[string]any
	// TaskID and AgentTask: a Claude task row and whether it reports a
	// subagent itself (task_type local_agent, or a subagent_type);
	// otherwise only a stored link tells.
	TaskID    string
	AgentTask bool
	// Linked: a stored link names the task a subagent (resolveSubagent).
	Linked bool
	// Codex collab call of the row's thread: the threads its spawnAgent
	// created (Spawned) and a resumeAgent resumed (Resumed).
	Spawned, Resumed []string
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

const (
	toolInputLimit  = 1_000
	toolOutputLimit = 4_000
	textEventLimit  = 60_000
)

// bounded truncates on a rune boundary and marks the cut.
func bounded(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

// Leave room for JSON escaping (up to 6 bytes per input byte) and the SSE
// envelope under the Legacy client's 4 MiB scanner limit.
const eventLargeTextLimit = 256 << 10

// largeEventText bounds text stored in a single newly exposed output field.
func largeEventText(text string) (string, bool) {
	return cutText(text, eventLargeTextLimit)
}

// cutText cuts text to limit bytes at the start of a character.
func cutText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], true
}

// boundedFailure bounds a provider failure text to failureTextLimit bytes
// with its cut mark included (snapshot last_turn.failure, maxLength 2000):
// a text that fits is unchanged; a longer one is cut on a rune boundary so
// that it and "…" fit.
func boundedFailure(value string) string {
	if len(value) <= failureTextLimit {
		return value
	}
	cut := failureTextLimit - len("…")
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

// millis converts a provider's Unix milliseconds; nil stays unknown.
func millis(value *int64) *time.Time {
	if value == nil || *value <= 0 {
		return nil
	}
	at := time.UnixMilli(*value).UTC()
	return &at
}

// seconds converts a provider's Unix seconds; nil stays unknown.
func seconds(value *int64) *time.Time {
	if value == nil || *value <= 0 {
		return nil
	}
	at := time.Unix(*value, 0).UTC()
	return &at
}

// stamp parses an RFC 3339 provider timestamp; an empty or bad one is unknown.
func stamp(value string) *time.Time {
	at, err := time.Parse(time.RFC3339Nano, value)
	if value == "" || err != nil {
		return nil
	}
	at = at.UTC()
	return &at
}

// The conversation document holds 16 MiB, so every variable
// field read from a provider is bounded before it is applied. Display text
// is cut visibly; protocol identity (thread, turn, message, task and item
// IDs, models, enums) is never rewritten: a row with one beyond its bound is
// not applied at all.
const (
	idLimit           = 200 // a provider ID: turn, tool, task, message, item, session
	nameLimit         = 256 // a tool name, a model, a method, a status
	descriptionLimit  = 1_000
	turnMessagesLimit = 128 // message IDs one turn names (V1 holds at most 100 per participant)
)

// normalized bounds the display fields of one observation and reports
// whether its protocol fields fit their bounds.
func normalized(o observation) (observation, bool) {
	ok := len(o.turnID) <= idLimit && len(o.messageID) <= idLimit && len(o.conversationID) <= idLimit &&
		len(o.source) <= idLimit && len(o.model) <= nameLimit
	// The short view bounds most display fields. Reasoning instead has a
	// storage ceiling that keeps its SSE frame readable by Legacy.
	if o.kind == obsReasoning {
		ok = ok && len(o.itemID) <= idLimit
		o.text, o.storageCut = largeEventText(o.text)
	}
	if o.kind == obsPlan {
		payload, err := json.Marshal(o.plan)
		ok = ok && err == nil && len(payload) <= planPayloadLimit
	}
	if o.tool != nil {
		tool := *o.tool
		ok = ok && len(tool.ID) <= idLimit && len(tool.Phase) <= nameLimit
		tool.Name = bounded(tool.Name, nameLimit)
		o.tool = &tool
	}
	if o.subagent != nil {
		ok = ok && len(o.subagent.Kind) <= nameLimit && len(o.subagent.TaskID) <= idLimit &&
			len(o.subagent.Spawned)+len(o.subagent.Resumed) <= spawnedLimit
		var linked []string // the IDs a link would keep
		if o.subagent.AgentTask && o.subagent.Kind == "task_started" {
			toolUseID, _ := o.subagent.Data["tool_use_id"].(string)
			linked = append(linked, toolUseID)
		}
		for _, id := range slices.Concat(o.subagent.Spawned, o.subagent.Resumed, linked) {
			ok = ok && len(id) <= idLimit
		}
	}
	if o.turn != nil {
		turn := *o.turn
		ok = ok && len(turn.Kind) <= nameLimit && len(turn.Status) <= nameLimit && len(turn.MessageIDs) <= turnMessagesLimit && len(turn.LocalCommand) <= nameLimit
		for _, id := range turn.MessageIDs {
			ok = ok && len(id) <= idLimit
		}
		turn.Result, turn.ResultCut = largeEventText(turn.Result)
		o.turn = &turn
	}
	if o.background != nil {
		background := *o.background
		ok = ok && len(background.TaskID) <= idLimit && len(background.Phase) <= nameLimit
		o.background = &background
	}
	if o.compact != nil {
		ok = ok && len(o.compact.OccurrenceID) <= idLimit && len(o.compact.Trigger) <= nameLimit && len(o.compact.TurnID) <= idLimit && len(o.compact.Phase) <= nameLimit
	}
	if o.context != nil {
		ok = ok && len(o.context.Model) <= nameLimit && len(o.context.PercentageBase) <= nameLimit
	}
	if o.rpc != nil {
		ok = ok && len(o.rpc.Method) <= nameLimit && len(o.rpc.ID) <= idLimit
	}
	return o, ok
}
