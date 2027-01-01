package conversation

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// Snapshot is the /v1/conversations view of a conversation: everything a
// client needs to render the current state without replaying history
// (docs/conversation-contract.md). It reflects every event up to StateSeq;
// EventSeq is the last published one.
type Snapshot struct {
	ID           string     `json:"id"`
	SessionID    string     `json:"session_id"`
	Status       string     `json:"status"`
	StatusReason string     `json:"status_reason,omitempty"`
	StateSeq     uint64     `json:"state_seq"`
	EventSeq     uint64     `json:"event_seq"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	StoppedAt    *time.Time `json:"stopped_at,omitempty"`
	// IdleSeconds: the idle stop in force while the conversation is open.
	IdleSeconds  *int                  `json:"idle_seconds,omitempty"`
	Participants []ParticipantSnapshot `json:"participants"`

	// ServiceControlled turns off ordinary message commands.
	ServiceControlled bool `json:"service_controlled,omitempty"`

	// Messenger: "on" or "unsupported", what the sandbox gives
	// the conversation; absent without the messenger.
	Messenger      string `json:"messenger,omitempty"`
	MessengerScope string `json:"messenger_scope,omitempty"`
}

// ParticipantSnapshot is one participant's current state. Absent values are
// unknown or do not apply.
type ParticipantSnapshot struct {
	Role                 Role       `json:"role"`
	Agent                AgentSpec  `json:"agent"`
	NativeConversationID string     `json:"native_conversation_id,omitempty"`
	State                AgentState `json:"state"`
	StateReason          string     `json:"state_reason,omitempty"`
	StatePhase           string     `json:"state_phase,omitempty"` // a failed Codex start's handshake step
	// Waiting: the start waits for the sandbox or for its last Create's
	// outcome; absent when it does not wait.
	Waiting         *StartWait    `json:"waiting,omitempty"`
	Generation      int           `json:"generation"`
	ExecutionID     string        `json:"execution_id,omitempty"`
	Stream          *StreamHealth `json:"stream,omitempty"`
	Turn            *TurnSnapshot `json:"turn,omitempty"`
	ActiveTools     []ActiveTool  `json:"active_tools"`
	BackgroundTasks []string      `json:"background_tasks"`
	// More tools or tasks run than the lists hold (bounded memory).
	ActiveToolsIncomplete     bool     `json:"active_tools_incomplete,omitempty"`
	BackgroundTasksIncomplete bool     `json:"background_tasks_incomplete,omitempty"`
	Busy                      []string `json:"busy"`
	// Inbox is the participant's messages without an outcome, in order.
	Inbox []InboxItem `json:"inbox"`
	// Operations are its open operations (step 3), in acceptance order.
	Operations  []Operation              `json:"operations"`
	Context     *execution.ClaudeContext `json:"context,omitempty"`
	Observation *execution.Observation   `json:"observation,omitempty"`
	// Selection: what the current process runs with, and which
	// of it the provider confirmed (absent without a process); Agent stays
	// the requested spec. Process: when that process started and its CLI
	// version (read with the snapshot). LastTurn: the last published turn
	// end; UsageTotals: the usage over the conversation's life.
	Selection   *RunningSelection `json:"selection,omitempty"`
	Process     *ProcessInfo      `json:"process,omitempty"`
	LastTurn    *LastTurn         `json:"last_turn,omitempty"`
	UsageTotals UsageTotals       `json:"usage_totals"`
}

func ParticipantWorking(p ParticipantSnapshot) bool {
	return p.State == AgentWorking ||
		p.State == AgentReady && (len(p.BackgroundTasks) != 0 || p.BackgroundTasksIncomplete)
}

type ExecutionWork struct {
	ID      string
	Working bool
}

type WorkSummary struct {
	Working bool
	// TurnRunning: a participant runs a turn, also one the provider only
	// answered (answeredTurn), which Working does not count.
	TurnRunning bool
	// BackgroundOnly: no participant runs a turn, and work that outlived one
	// is known. Working alone does not tell: it is true for a Claude task and
	// false for a Codex command.
	BackgroundOnly bool
	// Uncertain: neither a turn nor background work is known, only that some
	// may have been missed.
	Uncertain  bool
	Executions [2]ExecutionWork
}

// WorkSummary uses the Mattermost working rule and identifies the current
// executions whose observations can describe that work.
func (c Conversation) WorkSummary() WorkSummary {
	var summary WorkSummary
	background := false
	for _, p := range c.Participants {
		if !p.Role.Valid() {
			continue
		}
		working := ParticipantWorking(ParticipantSnapshot{
			State: p.State, BackgroundTasks: p.Background, BackgroundTasksIncomplete: p.backgroundUnknown(),
		})
		summary.Working = summary.Working || working
		summary.TurnRunning = summary.TurnRunning || p.State == AgentWorking || p.answeredTurn()
		background = background || p.backgroundKnown()
		if p.ExecutionID != "" && !p.ProcessEnded {
			summary.Executions[p.Role.index()] = ExecutionWork{ID: p.ExecutionID, Working: working}
		}
	}
	summary.BackgroundOnly = background && !summary.TurnRunning
	summary.Uncertain = summary.Working && !background && !summary.TurnRunning
	return summary
}

// InboxItem is one message of a participant's inbox in the snapshot; the
// message itself is read with GET …/messages/{id}.
type InboxItem struct {
	ID         string    `json:"id"`
	State      string    `json:"state"`
	AcceptedAt time.Time `json:"accepted_at"`
}

// TurnSnapshot is the running turn.
type TurnSnapshot struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	MessageIDs []string   `json:"message_ids,omitempty"`
}

// ActiveTool is a tool of the running process that has started and not
// ended. Tool IDs are unique within one participant generation.
type ActiveTool struct {
	ID string `bson:"id" json:"tool_id"`
	// TurnID is the turn that started the tool; a Codex background terminal
	// outlives it.
	TurnID    string     `bson:"turn_id,omitempty" json:"turn_id,omitempty"`
	Name      string     `bson:"name,omitempty" json:"name,omitempty"`
	Input     string     `bson:"input,omitempty" json:"input,omitempty"`
	StartedAt *time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
}

// StreamHealth is V1's connection to the runtime journal of the current
// process: attached, or reconnecting after a failed read. It is memory only:
// a Manager restart starts it again from the saved cursor.
type StreamHealth struct {
	RuntimeIncarnation string    `json:"runtime_incarnation,omitempty"`
	State              string    `json:"state"`
	Since              time.Time `json:"since"`
}

// Stream states.
const (
	StreamAttached     = "attached"
	StreamReconnecting = "reconnecting"
)

// Busy reasons: why a participant is not idle.
const (
	BusyTurn       = "turn"
	BusyBackground = "background_task"
	// BusyInput: messages wait for the participant or its confirmation.
	BusyInput = "input"
	// BusyOperation: an open cancel (step 3).
	BusyOperation = "operation"
)

// PublicStatus adds the stopping phase: a saved stop intent whose processes
// are not confirmed ended yet.
func (c Conversation) PublicStatus() string {
	if !c.Status.Terminal() && c.StopStatus != "" {
		return "stopping"
	}
	return string(c.Status)
}

// Snapshot projects the conversation for /v1/conversations.
func (c Conversation) Snapshot() Snapshot {
	published := c.EventSeq - min(c.Unpublished, c.EventSeq)
	snapshot := Snapshot{ID: c.ID, SessionID: c.SessionID, Status: c.PublicStatus(), StatusReason: c.StatusReason, StateSeq: c.EventSeq, EventSeq: published,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, StoppedAt: c.StoppedAt, IdleSeconds: c.IdleSeconds, Participants: []ParticipantSnapshot{},
		Messenger: c.Messenger, MessengerScope: c.MessengerScope, ServiceControlled: c.ServiceControlled}
	if c.StopStatus != "" && !c.Status.Terminal() {
		snapshot.StatusReason = c.StopReason
	}
	for _, a := range c.Participants {
		participant := ParticipantSnapshot{Role: a.Role, Agent: a.Spec, State: a.State, StateReason: a.StateReason, StatePhase: a.StatePhase, Waiting: a.Wait, Generation: a.Generation,
			ExecutionID: a.ExecutionID, Stream: a.Stream, Context: a.Context, Observation: a.Observation,
			ActiveTools: slices.Clone(a.ActiveTools), BackgroundTasks: slices.Clone(a.Background), Busy: a.busy(),
			ActiveToolsIncomplete: a.ToolsOverflow, BackgroundTasksIncomplete: a.backgroundUnknown(), Inbox: []InboxItem{},
			Selection: a.runningSelectionView(), LastTurn: a.LastTurn.clone(), UsageTotals: a.usageTotals()}
		if a.Process != nil && a.runsProcess() && a.Process.Generation == a.Generation {
			process := *a.Process
			process.StartedAt = cloneTime(process.StartedAt)
			participant.Process = &process
		}
		for _, entry := range c.Inbox {
			if entry.To == a.Role {
				participant.Inbox = append(participant.Inbox, InboxItem{ID: entry.ID, State: entry.State, AcceptedAt: entry.AcceptedAt})
			}
		}
		if len(participant.Inbox) > 0 {
			participant.Busy = append(participant.Busy, BusyInput)
		}
		participant.Operations = []Operation{}
		for _, o := range cloneOperations(c.Operations) {
			if o.Role == a.Role {
				participant.Operations = append(participant.Operations, o)
			}
		}
		if len(participant.Operations) > 0 {
			participant.Busy = append(participant.Busy, BusyOperation)
		}
		if participant.ActiveTools == nil {
			participant.ActiveTools = []ActiveTool{}
		}
		if participant.BackgroundTasks == nil {
			participant.BackgroundTasks = []string{}
		}
		if a.ConversationStarted {
			participant.NativeConversationID = a.ConversationID
		}
		if a.State == AgentWorking && a.TurnID != "" {
			participant.Turn = &TurnSnapshot{ID: a.TurnID, Kind: a.TurnKind, StartedAt: a.TurnStartedAt, MessageIDs: slices.Clone(a.TurnMessages)}
		}
		snapshot.Participants = append(snapshot.Participants, participant)
	}
	return snapshot
}

// busy lists why the participant is not idle (contract: busy).
func (a Participant) busy() []string {
	reasons := []string{}
	if a.State == AgentWorking || a.answeredTurn() || a.turnUnknown() {
		reasons = append(reasons, BusyTurn)
	}
	if len(a.Background) > 0 || a.backgroundUnknown() {
		reasons = append(reasons, BusyBackground)
	}
	return reasons
}

// ForConversations is an event as /v1/conversations publishes it: events
// stored before the engine was renamed keep their old status type.
func (e Event) ForConversations() Event {
	if e.Type == legacyEventPairStatus {
		e.Type = EventConversationStatus
	}
	return e
}

// legacyEventPairStatus is the name EventConversationStatus was stored under
// before the engine was renamed; such events are still read.
const legacyEventPairStatus = "pair.status"

// WireEvent is one event as GET /v1/conversations/{id}/events serves it
// (docs/conversation-contract.md, Envelope).
type WireEvent struct {
	ConversationID string `json:"conversation_id"`
	Event
}

// Wire is the event in its /v1/conversations envelope: its short view.
func (e Event) Wire() WireEvent {
	return WireEvent{ConversationID: e.ConversationID, Event: e.ForConversations().ShortView()}
}

// CaughtUpFrame follows a stream's backlog: besides the cursor it names the
// process each participant runs and V1's connection to its runtime, so a
// client tells a reconnect of the same execution and runtime from a new one.
type CaughtUpFrame struct {
	Seq          uint64            `json:"seq"`
	StateSeq     uint64            `json:"state_seq"`
	Participants []CaughtUpProcess `json:"participants"`
}

// CaughtUpProcess is one participant's process in a caught_up frame.
type CaughtUpProcess struct {
	Role        Role          `json:"role"`
	Generation  int           `json:"generation"`
	ExecutionID string        `json:"execution_id,omitempty"`
	Stream      *StreamHealth `json:"stream,omitempty"`
}

// CaughtUp is the caught_up frame of c after cursor.
func (c Conversation) CaughtUp(cursor uint64) any {
	frame := CaughtUpFrame{Seq: cursor, StateSeq: c.EventSeq, Participants: []CaughtUpProcess{}}
	for _, a := range c.Participants {
		frame.Participants = append(frame.Participants, CaughtUpProcess{Role: a.Role, Generation: a.Generation, ExecutionID: a.ExecutionID, Stream: a.Stream})
	}
	return frame
}
