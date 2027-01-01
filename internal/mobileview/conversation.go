package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Conversation is the only form in which a conversation's state reaches a
// mobile device. The web snapshot's process details, open tools with
// their input, inbox, operations, observation, usage totals and native
// identifiers are never sent; the conversation's content is read from its
// feed.
type Conversation struct {
	ID           string                    `json:"id"`
	SessionID    string                    `json:"session_id"`
	Status       string                    `json:"status"`
	StatusReason string                    `json:"status_reason,omitempty"`
	StateSeq     uint64                    `json:"state_seq"`
	EventSeq     uint64                    `json:"event_seq"`
	CreatedAt    time.Time                 `json:"created_at"`
	UpdatedAt    time.Time                 `json:"updated_at"`
	StoppedAt    *time.Time                `json:"stopped_at,omitempty"`
	LinkedChat   string                    `json:"linked_chat,omitempty"`
	Participants []ConversationParticipant `json:"participants"`
	Actions      ConversationActions       `json:"actions"`
}

type ConversationDetails struct {
	Conversation
	Messenger     string `json:"messenger,omitempty"`
	AsksQuestions bool   `json:"asks_questions"`
}

func DetailedConversation(c conversation.Conversation, linkedChat string) ConversationDetails {
	view := ConversationDetails{Conversation: FromConversation(c, linkedChat), AsksQuestions: c.AsksQuestions()}
	switch c.Messenger {
	case conversation.MessengerUnsupported:
		view.Messenger = conversation.MessengerUnsupported
	case "", conversation.MessengerOn:
		if c.MessengerScope == "" || c.MessengerScope == string(session.MessengerProject) {
			view.Messenger = string(session.MessengerPosition(c.Messenger == conversation.MessengerOn, c.MessengerScope))
		}
	}
	return view
}

// ConversationParticipant is one participant. CanSend: a message to it
// would be accepted now. CanCancel: its turn can be canceled; it comes
// with turn.id, which the cancel must send as expected_turn_id.
type ConversationParticipant struct {
	Role        string               `json:"role"`
	Agent       SessionAgent         `json:"agent"`
	State       string               `json:"state"`
	StateReason string               `json:"state_reason,omitempty"`
	Generation  int                  `json:"generation"`
	Waiting     bool                 `json:"waiting"`
	Connection  string               `json:"connection,omitempty"`
	Context     *ConversationContext `json:"context,omitempty"`
	Turn        *ConversationTurn    `json:"turn,omitempty"`
	CanSend     bool                 `json:"can_send"`
	CanCancel   bool                 `json:"can_cancel"`
}

func participantAgent(p conversation.ParticipantSnapshot) SessionAgent {
	agent := SessionAgent{Kind: p.Agent.Kind, Model: p.Agent.Model, Effort: p.Agent.Effort}
	executionID := p.ExecutionID
	if p.Process != nil {
		executionID = p.Process.ExecutionID
	}
	if s := p.Selection; s != nil && s.Generation == p.Generation && s.ExecutionID == executionID {
		agent.Model, agent.Effort = s.Model, s.Effort
	}
	return agent
}

// ConversationContext reports token usage and the basis of the displayed limit.
type ConversationContext struct {
	Used           int64  `json:"used"`
	Limit          *int64 `json:"limit,omitempty"`
	PercentageBase string `json:"percentage_base,omitempty"`
}

func participantContext(agent SessionAgent, value *execution.ClaudeContext) *ConversationContext {
	if value == nil || value.Used < 0 {
		return nil
	}
	// Claude can report a resolved name for a requested alias.
	if agent.Kind == "codex" && value.Model != "" && agent.Model != "" && value.Model != agent.Model {
		return nil
	}
	limit := value.Limit
	if limit == nil {
		if value.PercentageBase == "threshold" {
			limit = value.Threshold
		} else {
			limit = value.Window
		}
	}
	if limit != nil && *limit <= 0 {
		limit = nil
	}
	view := &ConversationContext{Used: value.Used, Limit: limit}
	if limit != nil && (value.PercentageBase == "window" || value.PercentageBase == "threshold") {
		view.PercentageBase = value.PercentageBase
	}
	return view
}

type ConversationTurn struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
}

// ConversationActions are the commands the server would accept now, by the
// rules its handlers refuse with; every command is still checked, and the
// app must survive any refusal whatever a flag says. CanSend: a message to
// at least one participant would be accepted (by state: a full inbox or a
// backlog still refuses for a while). CanStop: the conversation is open
// and not stopping.
type ConversationActions struct {
	CanSend     bool   `json:"can_send"`
	SendBlocked string `json:"send_blocked,omitempty"`
	CanStop     bool   `json:"can_stop"`
}

// Linked chats: where else the conversation is visible. LinkedChatUnknown:
// the links could not be read.
const (
	LinkedChatMattermost = "mattermost"
	LinkedChatTelegram   = "telegram"
	LinkedChatUnknown    = "unknown"
)

// FromConversation builds the mobile view of c; linkedChat is one of the
// LinkedChat values or empty.
func FromConversation(c conversation.Conversation, linkedChat string) Conversation {
	snapshot := c.Snapshot()
	view := Conversation{ID: snapshot.ID, SessionID: snapshot.SessionID, Status: snapshot.Status, StatusReason: Code(snapshot.StatusReason),
		StateSeq: snapshot.StateSeq, EventSeq: snapshot.EventSeq, CreatedAt: snapshot.CreatedAt, UpdatedAt: snapshot.UpdatedAt,
		StoppedAt: snapshot.StoppedAt, LinkedChat: linkedChat, Participants: []ConversationParticipant{}}
	// The rules of SendMessage and admissible: the conversation is open
	// (provisioning too: a message waits for the sandbox), not stopping and
	// not service controlled, and the participant is not stopped.
	open := view.Status == string(conversation.StatusActive) || view.Status == string(conversation.StatusProvisioning)
	for _, p := range snapshot.Participants {
		agent := participantAgent(p)
		participant := ConversationParticipant{Role: string(p.Role), Agent: agent,
			State: string(p.State), StateReason: Code(p.StateReason), Generation: p.Generation, Waiting: p.Waiting != nil, Context: participantContext(agent, p.Context),
			CanSend: open && !snapshot.ServiceControlled && p.State != conversation.AgentStopped}
		if p.Stream != nil {
			participant.Connection = Code(p.Stream.State)
		}
		if p.Turn != nil {
			participant.Turn = &ConversationTurn{ID: p.Turn.ID, Kind: Code(p.Turn.Kind), StartedAt: p.Turn.StartedAt}
		}
		if turn, ok := c.CancelableTurn(p.Role); ok {
			// A Codex turn the provider answered is cancelable without a
			// running turn in the snapshot.
			if participant.Turn == nil || participant.Turn.ID != turn {
				participant.Turn = &ConversationTurn{ID: turn}
			}
			participant.CanCancel = true
		}
		view.Participants = append(view.Participants, participant)
		view.Actions.CanSend = view.Actions.CanSend || participant.CanSend
	}
	if !view.Actions.CanSend {
		view.Actions.SendBlocked = sendBlocked(c)
	}
	view.Actions.CanStop = open
	return view
}

// sendBlocked explains why no participant can receive a message.
func sendBlocked(c conversation.Conversation) string {
	switch {
	case c.Status.Terminal():
		return "stopped"
	case c.ServiceControlled:
		return "service_controlled"
	case c.StopStatus != "":
		return "stopping"
	default:
		return "agent_stopped"
	}
}

// SessionConversation is one conversation of a session's list.
type SessionConversation struct {
	ID         string    `json:"id"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	LinkedChat string    `json:"linked_chat,omitempty"`
}

// SessionConversations is the answer of a session's conversation list:
// current is the conversation a client opens by default, if one is.
type SessionConversations struct {
	Conversations []SessionConversation `json:"conversations"`
	Current       *SessionConversation  `json:"current"`
}

// Message is the only form in which a message reaches a mobile device.
// Text is the user's text: without V1's block of attachment paths, and for
// a message from another sandbox without V1's label of its source. When
// the stored text does not have exactly those, it is sent whole and
// Incomplete says so (text_composed). A message from another sandbox names
// its source's kind, sandbox and agent, never that sandbox's session or
// conversation.
type Message struct {
	ID          string       `json:"id"`
	To          string       `json:"to"`
	From        string       `json:"from,omitempty"`
	State       string       `json:"state"`
	StateReason string       `json:"state_reason,omitempty"`
	Delivery    string       `json:"delivery"`
	Revision    int          `json:"revision"`
	Text        string       `json:"text"`
	Attachments []Attachment `json:"attachments"`
	AcceptedAt  time.Time    `json:"accepted_at"`
	SentAt      *time.Time   `json:"sent_at,omitempty"`
	ReceivedAt  *time.Time   `json:"received_at,omitempty"`
	DeliveredAt *time.Time   `json:"delivered_at,omitempty"`
	TurnID      string       `json:"turn_id,omitempty"`
	Outside     *Outside     `json:"outside,omitempty"`
	Incomplete  *Incomplete  `json:"incomplete,omitempty"`
	// ClientRef is the sender's own reference of the message (POST
	// messages' client_ref), shown only to its owner: a device matches its
	// pending line with the stored message by it when an answer was lost.
	// Filled once the server stores it.
	ClientRef string `json:"client_ref,omitempty"`
}

// Incomplete marks a value the server could not give exactly, with the
// reason as a code.
type Incomplete struct {
	ReasonCode string `json:"reason_code"`
}

// IncompleteTextComposed: the text is the agent's composed text, sent
// whole because the user's part could not be told from it exactly.
const IncompleteTextComposed = "text_composed"

type Attachment struct {
	File string `json:"file"`
	Name string `json:"name"`
}

func FromAttachment(file string) Attachment {
	return Attachment{File: file, Name: session.AttachmentDisplayName(file)}
}

// Outside is the source of a message from another sandbox.
type Outside struct {
	Kind    string `json:"kind"`
	Sandbox string `json:"sandbox"`
	Agent   string `json:"agent,omitempty"`
}

const OutsideSandbox = "sandbox"

func FromMessage(m conversation.Message) Message {
	view := Message{ID: m.ID, To: string(m.To), From: string(m.From), State: m.State, Delivery: m.Delivery, Revision: m.Revision, Text: m.Text,
		Attachments: []Attachment{}, AcceptedAt: m.AcceptedAt, SentAt: m.SentAt, ReceivedAt: m.ReceivedAt, DeliveredAt: m.DeliveredAt}
	if m.StateReason != nil {
		view.StateReason = Code(*m.StateReason)
	}
	if m.TurnID != nil {
		view.TurnID = *m.TurnID
	}
	for _, file := range m.Attachments {
		view.Attachments = append(view.Attachments, FromAttachment(file.File))
	}
	text, exact := m.Text, true
	if m.Outside != nil {
		view.Outside = &Outside{Kind: OutsideSandbox, Sandbox: m.Outside.Sandbox, Agent: Code(m.Outside.Agent)}
		text, exact = conversation.SplitOutsideLabel(text, *m.Outside)
	}
	if exact {
		text, exact = conversation.SplitComposedText(text, m.Attachments)
	}
	if exact {
		view.Text = text
	} else {
		view.Incomplete = &Incomplete{ReasonCode: IncompleteTextComposed}
	}
	return view
}

// Operation is the only form in which an operation (a turn's cancel)
// reaches a mobile device; the provider's answer is never sent.
type Operation struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	Participant  string     `json:"participant"`
	State        string     `json:"state"`
	StateReason  string     `json:"state_reason,omitempty"`
	TargetTurnID string     `json:"target_turn_id,omitempty"`
	RequestedAt  time.Time  `json:"requested_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

func FromOperation(o conversation.Operation) Operation {
	view := Operation{ID: o.ID, Kind: o.Kind, Participant: string(o.Role), State: o.State, RequestedAt: o.RequestedAt, CompletedAt: o.CompletedAt}
	if o.StateReason != nil {
		view.StateReason = Code(*o.StateReason)
	}
	if o.TargetTurnID != nil {
		view.TargetTurnID = *o.TargetTurnID
	}
	return view
}
