package conversation

import (
	"context"
	"errors"
	"reflect"
	"time"
)

// OperationCancel interrupts the running turn of one participant.
const OperationCancel = "cancel"

// Operation states: requested → sent → completed | failed | unknown, or
// requested → noop.
const (
	OperationRequested = "requested"
	OperationSent      = "sent"
	OperationCompleted = "completed"
	OperationFailed    = "failed"
	OperationUnknown   = "unknown"
	OperationNoop      = "noop"
)

// OperationCommand is the stored command of an operation, written before
// the save that accepts it: it reserves the idempotency key, in the key
// space messages share, and keeps what a repeat is compared with.
type OperationCommand struct {
	QuestionNumber int64     `bson:"question_number,omitempty"`
	ConversationID string    `bson:"conversation_id"`
	OperationID    string    `bson:"operation_id"`
	Kind           string    `bson:"op_kind"`
	Role           Role      `bson:"participant"`
	ExpectedTurnID string    `bson:"expected_turn_id,omitempty"`
	IdempotencyKey string    `bson:"idempotency_key"`
	Fingerprint    string    `bson:"fingerprint"`
	CreatedAt      time.Time `bson:"created_at"`
}

// Command is what an idempotency key names in a conversation: the payload
// of the message its request created or the command of its operation,
// never both (one key space).
type Command struct {
	Payload   *MessagePayload
	Operation *OperationCommand
}

// OperationRequest is the write an operation makes to its process, reserved
// by the save that marks it sent: an answer is the operation's only when it
// matches all of it.
type OperationRequest struct {
	Generation  int    `bson:"generation"`
	ExecutionID string `bson:"execution_id"`
	// RPCID is a Codex request's ID, RequestID a Claude control request's.
	RPCID     int64  `bson:"rpc_id,omitempty"`
	RequestID string `bson:"request_id,omitempty"`
}

// Answers to an operation's request (OperationAnswer.Outcome), as the
// provider gave them.
const (
	// answerAccepted: a Codex result object, or the success of a Claude CLI
	// that does not say what its interrupt did (one that does not read the
	// selector).
	answerAccepted = "accepted"
	// What a Claude interrupt did, as the CLI answers it: it
	// stopped the turn under way (stopped), it named no message of the
	// current turn and did nothing (spared), or no turn was under way
	// (idle).
	answerStopped = "stopped"
	answerSpared  = "spared"
	answerIdle    = "idle"
	// answerError: an error answer. Neither JSON-RPC nor the Claude CLI
	// promises that a failed request had no effect, and no refusal of an
	// interrupt before any effect is probed: what it did is not known.
	answerError = "error"
	// answerUnreadable: an answer V1 cannot read as one of the others.
	answerUnreadable = "unreadable"
)

// OperationAnswer is the provider's answer to an operation's request, saved
// with the output that carried it, and shown with the operation.
type OperationAnswer struct {
	Outcome string    `bson:"outcome" json:"outcome"`
	Code    int       `bson:"code,omitempty" json:"code,omitempty"`
	Message string    `bson:"message,omitempty" json:"message,omitempty"`
	At      time.Time `bson:"at" json:"at"`
}

// OperationTurnEnd is the end of a turn an operation waits for, saved with
// the output that carried it: matched by its generation and turn ID.
// Native: the provider reported the end; otherwise V1 concluded it (the
// next turn started, the process ended), which proves the turn is over
// but not how it ended.
type OperationTurnEnd struct {
	Status string    `bson:"status" json:"status"`
	Native bool      `bson:"native" json:"native"`
	At     time.Time `bson:"at" json:"at"`
}

// Operation is a cancel of one participant's running turn. Open ones are in
// Conversation.Operations; a finished one moves to FinishedOperations until
// its archived copy is confirmed stored (OperationRepository). Its answer
// and the end it waits for are stored apart, each by the save of the output
// that carried it, so either order survives a Manager restart.
type Operation struct {
	QuestionAction *QuestionAction `bson:"question_action,omitempty" json:"-"`
	ConversationID string          `bson:"conversation_id" json:"-"`
	ID             string          `bson:"operation_id" json:"id"`
	Kind           string          `bson:"op_kind" json:"kind"`
	Role           Role            `bson:"participant" json:"participant"`
	State          string          `bson:"state" json:"state"`
	StateReason    *string         `bson:"state_reason,omitempty" json:"state_reason"`
	TargetTurnID   *string         `bson:"target_turn_id,omitempty" json:"target_turn_id"`
	RequestedAt    time.Time       `bson:"requested_at" json:"requested_at"`
	SentAt         *time.Time      `bson:"sent_at,omitempty" json:"sent_at,omitempty"`
	CompletedAt    *time.Time      `bson:"completed_at,omitempty" json:"completed_at"`
	// Generation is the process the target turn ran in.
	Generation int               `bson:"generation,omitempty" json:"-"`
	Request    *OperationRequest `bson:"request,omitempty" json:"-"`
	// Answer and TargetEnd are the evidence the outcome rests on, shown as
	// the provider gave it: its answer, and the end of the target turn.
	Answer    *OperationAnswer  `bson:"answer,omitempty" json:"answer,omitempty"`
	TargetEnd *OperationTurnEnd `bson:"target_end,omitempty" json:"target_end,omitempty"`
	// MessageID is the interrupt message (delivery: interrupt) whose
	// acceptance opened this cancel.
	MessageID string `bson:"message_id,omitempty" json:"message_id,omitempty"`
}

// Finished reports an operation in a final state.
func (o Operation) Finished() bool {
	switch o.State {
	case OperationCompleted, OperationFailed, OperationUnknown, OperationNoop:
		return true
	}
	return false
}

// SameOperationOutcome reports the same finished operation, also after a
// store round trip (millisecond UTC times).
func SameOperationOutcome(o, other Operation) bool {
	return reflect.DeepEqual(normalizeOperation(o), normalizeOperation(other))
}

func normalizeOperation(o Operation) Operation {
	o = cloneOperations([]Operation{o})[0]
	at := func(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }
	ptr := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		value := at(*t)
		return &value
	}
	o.RequestedAt, o.SentAt, o.CompletedAt = at(o.RequestedAt), ptr(o.SentAt), ptr(o.CompletedAt)
	if o.Answer != nil {
		o.Answer.At = at(o.Answer.At)
	}
	if o.TargetEnd != nil {
		o.TargetEnd.At = at(o.TargetEnd.At)
	}
	return o
}

// OperationRepository stores operation commands and archived outcomes.
type OperationRepository interface {
	// InsertOperationCommand stores an operation's command; false when its
	// key names a stored message or operation already, or its ID is stored.
	InsertOperationCommand(context.Context, OperationCommand) (bool, error)
	// CommandByKey is what key names in the conversation: ErrNotFound when
	// nothing.
	CommandByKey(ctx context.Context, conversationID, key string) (Command, error)
	// InsertOperationOutcome stores a finished operation once; a different
	// repeat is ErrConflict.
	InsertOperationOutcome(context.Context, Operation) error
	OperationOutcome(ctx context.Context, conversationID, operationID string) (Operation, error)
}

// cloneOperations copies operations deeply enough for a snapshot.
func cloneOperations(operations []Operation) []Operation {
	if operations == nil {
		return nil
	}
	out := make([]Operation, len(operations))
	for index, o := range operations {
		o.StateReason, o.TargetTurnID = cloneString(o.StateReason), cloneString(o.TargetTurnID)
		o.SentAt, o.CompletedAt = cloneTime(o.SentAt), cloneTime(o.CompletedAt)
		if o.Request != nil {
			request := *o.Request
			o.Request = &request
		}
		if o.Answer != nil {
			answer := *o.Answer
			o.Answer = &answer
		}
		if o.TargetEnd != nil {
			end := *o.TargetEnd
			o.TargetEnd = &end
		}
		out[index] = o
	}
	return out
}

func cloneString(s *string) *string {
	if s == nil {
		return nil
	}
	value := *s
	return &value
}

// inputHeld names the open operation that keeps input from role's process
// now, "" when none does: a cancel holds every input, new or the write of
// the message already sending, until it settled (its answer and its
// target's end, or the process's end). The cancel's own interrupt, replies
// to a tool call of the running turn (replyPeer), the handshake and
// read-only inspections are not input.
func (r *runner) inputHeld(role Role) string {
	for _, o := range r.conv.Operations {
		if o.Role == role {
			return o.Kind
		}
	}
	return ""
}

// errInputHeld: a write was not made because an operation holds the input.
var errInputHeld = errors.New("input is held by an open operation")
