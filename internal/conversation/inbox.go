package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"time"
)

// Message states exposed by the conversation API.
const (
	MessageAccepted  = "accepted"
	MessageSending   = "sending"
	MessageDelivered = "delivered"
	MessageUnknown   = "unknown"
	MessageFailed    = "failed"
	MessageCanceled  = "canceled"
)

// Delivery modes of a message.
const (
	DeliverySteer     = "steer"
	DeliveryInterrupt = "interrupt"
)

// Inbox bounds (contract): per participant, the unconfirmed messages and
// their content; per conversation, the outcomes not archived yet.
const (
	inboxMessages     = 20
	inboxBytes        = 8 << 20
	finishedAdmission = 200
	// liveInputLimit is one live input to a process: a message as written,
	// with its provider framing, must fit it.
	liveInputLimit = 256 << 10
	// maxRequeues bounds the definite refusals one message gets before it
	// fails.
	maxRequeues = 5
)

// encoderV1 names the way V1 writes a message to a provider process; a
// sending entry records it with everything its bytes depend on besides the
// payload (the sender's label included) and their digest, so a write is
// rebuilt byte for byte or not at all.
const encoderV1 = "v1"

// InboxEntry is one message that has no outcome yet, authoritative in the
// conversation document: it changes only with the conversation's own save,
// together with its events. Its content is the immutable payload PayloadRef
// names; an edit stores a new payload first and switches the reference and
// the revision in the conversation's save, so an edit whose save failed
// leaves only an unreferenced payload.
type InboxEntry struct {
	ID string `bson:"id"`
	To Role   `bson:"to"`
	// From is the sending participant of a partner message; empty for the
	// user.
	From       Role   `bson:"from,omitempty"`
	Seq        uint64 `bson:"seq"`
	State      string `bson:"state"`
	Revision   int    `bson:"revision"`
	PayloadRef string `bson:"payload_ref"`
	Delivery   string `bson:"delivery"`
	// ClientRef: the client's reference of the send that created the
	// message (client_ref.go), empty without one.
	ClientRef string `bson:"client_ref,omitempty"`
	// AfterTurn and AfterGeneration: a message with delivery interrupt
	// waits until this turn of that process no longer runs (it ended, or
	// its process did), whatever its cancel's outcome: it is never written
	// into the turn it interrupts.
	AfterTurn       string `bson:"after_turn,omitempty"`
	AfterGeneration int    `bson:"after_generation,omitempty"`
	// Bytes is the content size (text and attachments) for the inbox bound.
	Bytes      int        `bson:"bytes"`
	AcceptedAt time.Time  `bson:"accepted_at"`
	SentAt     *time.Time `bson:"sent_at,omitempty"`
	// ReceivedAt: the provider reported it received the message (Claude
	// command_lifecycle queued); it is not a delivery.
	ReceivedAt *time.Time `bson:"received_at,omitempty"`
	// StalledSince: the sending message got no receipt since then, its
	// write handed over and its participant quiet (retireStalled). Saved,
	// so a Manager restart continues the wait once the missed output is
	// read (a Codex process's restarts: its background terminals are not
	// known until asked again); a write that may be new (cleared and saved
	// before it), other input handed over, a turn start or end, a tool
	// start, lost output, anything not known quiet or a receipt clears it.
	StalledSince *time.Time `bson:"stalled_since,omitempty"`
	// WriteAttempts counts the writes of its current sequence (Send),
	// saved before each: at maxWriteAttempts no more are made, and its
	// receipt or the retirement settles it.
	WriteAttempts int `bson:"write_attempts,omitempty"`
	// Send is the immutable description of the write a sending entry made
	// or is about to make; nil while accepted.
	Send     *SendDescriptor `bson:"send,omitempty"`
	Requeues int             `bson:"requeues,omitempty"`
	// RateCounted: a partner message whose first send took its place in
	// the sender's messages_per_minute; a requeued one does not wait again.
	RateCounted bool `bson:"rate_counted,omitempty"`
	// Outside is the source of a message from another sandbox's agent.
	// From is empty for that message.
	Outside *OutsideOrigin `bson:"outside,omitempty"`
}

// OutsideOrigin is where a message from another sandbox came from, as V1
// stored it when the message was sent: the source sandbox and its
// conversation, the sandbox's one-word name then and the kind of the
// sending primary. V1 makes it, never the sending agent.
type OutsideOrigin struct {
	Sandbox        string `bson:"sandbox" json:"sandbox"`
	SessionID      string `bson:"session_id" json:"session_id"`
	ConversationID string `bson:"conversation_id" json:"conversation_id"`
	Agent          string `bson:"agent" json:"agent"`
}

// agentMessage reports a message an agent sent: the partner's or another
// sandbox's. Only a message that is neither is the user's.
func (e InboxEntry) agentMessage() bool { return e.From != "" || e.Outside != nil }

// SendDescriptor is stored by the save that makes an entry sending, before
// any byte is written: after a crash V1 knows what may have reached which
// process, and it never writes that message again.
type SendDescriptor struct {
	Encoder string `bson:"encoder"`
	Method  string `bson:"method"` // Claude: user; Codex: turn/start or turn/steer
	// ClientMessageID is the message's ID as written (Claude uuid, Codex
	// clientUserMessageId); NativeConversationID the session or thread it
	// was written to. The bytes follow from the descriptor and the payload.
	ClientMessageID      string `bson:"client_message_id"`
	NativeConversationID string `bson:"native_conversation_id"`
	TargetTurn           string `bson:"target_turn_id,omitempty"`
	RPCID                int64  `bson:"rpc_id,omitempty"`
	Generation           int    `bson:"generation"`
	ExecutionID          string `bson:"execution_id"`
	Revision             int    `bson:"revision"`
	PayloadRef           string `bson:"payload_ref"`
	Attempt              int    `bson:"attempt"`
	Priority             string `bson:"priority,omitempty"`
	// SenderLabel is the first line of a partner message as written.
	SenderLabel string `bson:"sender_label,omitempty"`
	// InputSeq is this write's sequence (execution.input_once): a write
	// repeated after a lost answer reaches the process at most once. A
	// message written again after a definite refusal gets a new one.
	InputSeq int64 `bson:"input_seq"`
	// Digest is the SHA-256 (hex) of the bytes written.
	Digest string `bson:"digest"`
}

// MessagePayload is the immutable content of one message version, stored
// under a random reference before any conversation save names it. The
// payload of the request that created the message carries its idempotency
// key and fingerprint.
type MessagePayload struct {
	ConversationID string `bson:"conversation_id"`
	MessageID      string `bson:"message_id"`
	Ref            string `bson:"ref"`
	To             Role   `bson:"to"`
	From           Role   `bson:"from,omitempty"`
	Delivery       string `bson:"delivery"`
	FromWeb        bool   `bson:"from_web,omitempty"`
	// Text is what the process gets: with attachments, the user's text and
	// the block of their paths (composedText), composed once at acceptance.
	Text string `bson:"text"`
	// Files are the attachments of this version, metadata of
	// the message view; their paths are in Text already. An earlier
	// release ignores them and sends Text.
	Files          []FileAttachment `bson:"files,omitempty"`
	IdempotencyKey string           `bson:"idempotency_key,omitempty"`
	Fingerprint    string           `bson:"fingerprint,omitempty"`
	// ClientRef: the client's reference of the send that created the
	// message (client_ref.go); later versions keep it.
	ClientRef string    `bson:"client_ref,omitempty"`
	CreatedAt time.Time `bson:"created_at"`
	// Outside: the content of a message from another sandbox;
	// Text then starts with V1's label of that source.
	Outside *OutsideOrigin `bson:"outside,omitempty"`
	// Question: the number of the question this message answers.
	Question int64 `bson:"question,omitempty"`
	// About: what the message says about its card, for the user.input event
	// of its admission. A version made by an edit has none.
	About *MessageAbout `bson:"about,omitempty"`
}

// size is the content size of a payload for the inbox bound: its text,
// the block of attachment paths included (the files are not read).
func (p MessagePayload) size() int { return len(p.Text) }

// Message is the public view of one message, and the stored outcome of a
// finished one.
type Message struct {
	ConversationID string `bson:"conversation_id" json:"-"`
	// PayloadRef names the payload of the message's final content; its text
	// and attachments are read from there.
	PayloadRef  string  `bson:"payload_ref" json:"-"`
	ID          string  `bson:"message_id" json:"id"`
	To          Role    `bson:"to" json:"to"`
	From        Role    `bson:"from,omitempty" json:"from,omitempty"`
	State       string  `bson:"state" json:"state"`
	StateReason *string `bson:"state_reason,omitempty" json:"state_reason"`
	Delivery    string  `bson:"delivery" json:"delivery"`
	Revision    int     `bson:"revision" json:"revision"`
	// ClientRef: the client's reference of the send that created the
	// message (client_ref.go); absent without one.
	ClientRef string `bson:"client_ref,omitempty" json:"client_ref,omitempty"`
	// Text is the text the agent gets (with attachments, their block of
	// paths too); Attachments the files of the current version, metadata
	// a client does not add to the text a second time.
	Text        string           `bson:"-" json:"text"`
	Attachments []FileAttachment `bson:"-" json:"attachments"`
	AcceptedAt  time.Time        `bson:"accepted_at" json:"accepted_at"`
	SentAt      *time.Time       `bson:"sent_at,omitempty" json:"sent_at"`
	// ReceivedAt: the provider reported it received the message (Claude
	// queued it); not a delivery.
	ReceivedAt  *time.Time `bson:"received_at,omitempty" json:"received_at"`
	DeliveredAt *time.Time `bson:"delivered_at,omitempty" json:"delivered_at"`
	TurnID      *string    `bson:"turn_id,omitempty" json:"turn_id"`
	Generation  *int       `bson:"generation,omitempty" json:"generation"`
	FinishedAt  *time.Time `bson:"finished_at,omitempty" json:"-"`

	// Outside: the source of a message from another sandbox.
	Outside *OutsideOrigin `bson:"outside,omitempty" json:"outside,omitempty"`
}

// SameOutcome reports two stored outcomes of one message that agree in
// every persistent field.
func SameOutcome(m, other Message) bool {
	m.Text, m.Attachments, other.Text, other.Attachments = "", nil, "", nil
	return reflect.DeepEqual(normalizeOutcome(m), normalizeOutcome(other))
}

// normalizeOutcome makes times comparable after a store round trip
// (millisecond UTC).
func normalizeOutcome(m Message) Message {
	at := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		value := t.UTC().Truncate(time.Millisecond)
		return &value
	}
	m.AcceptedAt = m.AcceptedAt.UTC().Truncate(time.Millisecond)
	m.SentAt, m.ReceivedAt, m.DeliveredAt, m.FinishedAt = at(m.SentAt), at(m.ReceivedAt), at(m.DeliveredAt), at(m.FinishedAt)
	return m
}

// Finished reports a final state: nothing changes the message any more.
func (m Message) Finished() bool {
	switch m.State {
	case MessageDelivered, MessageUnknown, MessageFailed, MessageCanceled:
		return true
	}
	return false
}

// view is the public view of an entry that has no outcome yet.
func (e InboxEntry) view(conversationID string) Message {
	m := Message{ConversationID: conversationID, ID: e.ID, To: e.To, From: e.From, Outside: e.Outside, State: e.State, Delivery: e.Delivery,
		Revision: e.Revision, PayloadRef: e.PayloadRef, ClientRef: e.ClientRef, AcceptedAt: e.AcceptedAt, SentAt: cloneTime(e.SentAt), ReceivedAt: cloneTime(e.ReceivedAt)}
	if e.Send != nil {
		generation := e.Send.Generation
		m.Generation = &generation
	}
	return m
}

// MessageRepository stores message payloads and archived outcomes.
type MessageRepository interface {
	// InsertMessagePayload stores an immutable payload; false when a
	// payload with its reference is stored already, or its idempotency key
	// names a stored message or operation (one key space, CommandByKey).
	InsertMessagePayload(context.Context, MessagePayload) (bool, error)
	MessagePayload(ctx context.Context, conversationID, messageID, ref string) (MessagePayload, error)
	// InsertMessageOutcome stores a finished message once. A repeat finds
	// the stored outcome: the same one is not an error, a different one is
	// ErrConflict (the outcome is not archived).
	InsertMessageOutcome(context.Context, Message) error
	MessageOutcome(ctx context.Context, conversationID, messageID string) (Message, error)
}

// messageFingerprint is the canonical fingerprint of a send request: its
// fields in a fixed order, the user's text (before the block of paths is
// added) and then each normalized attachment name in order, repeats
// included. Without attachments it is the original text-only fingerprint, byte for byte.
func messageFingerprint(to Role, delivery, text string, files []string) string {
	h := sha256.New()
	field := func(value string) {
		var size [8]byte
		for i, n := 0, len(value); i < 8; i, n = i+1, n>>8 {
			size[i] = byte(n)
		}
		h.Write(size[:])
		h.Write([]byte(value))
	}
	field(string(to))
	field(delivery)
	field(text)
	for _, file := range files {
		field(file)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// peerMessageID is the message ID of a partner request: the same request,
// replayed from the journal after a Manager restart, names the same message.
// It is a UUID, as a Claude stdin uuid must be.
func peerMessageID(conversationID, executionID, peerRequestID string) string {
	sum := sha256.Sum256([]byte(conversationID + "\x00" + executionID + "\x00" + peerRequestID))
	raw := sum[:16]
	raw[6] = raw[6]&0x0f | 0x50
	raw[8] = raw[8]&0x3f | 0x80
	return hex.EncodeToString(raw[0:4]) + "-" + hex.EncodeToString(raw[4:6]) + "-" + hex.EncodeToString(raw[6:8]) + "-" +
		hex.EncodeToString(raw[8:10]) + "-" + hex.EncodeToString(raw[10:16])
}

func cloneTime(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	value := *at
	return &value
}

func cloneEntries(entries []InboxEntry) []InboxEntry {
	entries = slices.Clone(entries)
	for index := range entries {
		e := &entries[index]
		e.SentAt, e.ReceivedAt = cloneTime(e.SentAt), cloneTime(e.ReceivedAt)
		if e.Send != nil {
			send := *e.Send
			e.Send = &send
		}
	}
	return entries
}

func cloneMessages(messages []Message) []Message {
	messages = slices.Clone(messages)
	for index := range messages {
		m := &messages[index]
		m.SentAt, m.DeliveredAt, m.FinishedAt = cloneTime(m.SentAt), cloneTime(m.DeliveredAt), cloneTime(m.FinishedAt)
		if m.StateReason != nil {
			reason := *m.StateReason
			m.StateReason = &reason
		}
		if m.TurnID != nil {
			turn := *m.TurnID
			m.TurnID = &turn
		}
		if m.Generation != nil {
			generation := *m.Generation
			m.Generation = &generation
		}
		m.Attachments = slices.Clone(m.Attachments)
	}
	return messages
}
