package conversation

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Errors of the message commands (contract: Send a message).
var (
	ErrMessageTooLarge   = errors.New("message does not fit one live input")
	ErrInboxFull         = errors.New("participant inbox is full")
	ErrMessageNotPending = errors.New("message is no longer accepted")
	ErrRevisionConflict  = errors.New("message revision changed")
	// ErrUnconfirmed: the conversation state a command needs is not
	// confirmed stored (a save or a store read failed); the command did
	// nothing that is known, and a repeat with the same key resolves it.
	ErrUnconfirmed = errors.New("conversation state is not confirmed stored")
)

// SendRequest is one message to a participant. Its key is required: a
// repeat of the key answers the message the first request made.
type SendRequest struct {
	OwnerID        string
	ConversationID string
	IdempotencyKey string
	To             Role
	Text           string
	Delivery       string
	FromWeb        bool
	// ClientRef is the client's reference for this send (client_ref.go);
	// empty when the client sent none.
	ClientRef string
	// Attachments are the names of uploaded files, in order;
	// normalize makes them as the upload does.
	Attachments []string
	// question is the number of the question this message answers.
	question int64
	// about is what it says about its card.
	about *MessageAbout
}

// maxKeyLength bounds an idempotency key.
const maxKeyLength = 200

func (request *SendRequest) normalize() error {
	if request.Delivery == "" {
		request.Delivery = DeliverySteer
	}
	names, valid := attachmentNames(request.Attachments)
	if !valid || !request.To.Valid() || (request.Delivery != DeliverySteer && request.Delivery != DeliveryInterrupt) || !userContent(request.Text, names) ||
		request.IdempotencyKey == "" || len(request.IdempotencyKey) > maxKeyLength || !validClientRef(request.ClientRef, request.IdempotencyKey) {
		return ErrInvalidInput
	}
	request.Attachments = names
	return nil
}

// userContent reports a user's text and attachments a message can carry:
// text, files or both. The text limit is the user's text; the block of
// paths counts in the live-input bound only.
func userContent(text string, attachments []string) bool {
	return (strings.TrimSpace(text) != "" || len(attachments) > 0) && utf8.RuneCountInString(text) <= maxUserInputChars
}

// SendMessage stores a message to a participant before it answers; the
// process gets it later, one message at a time (pump). A repeated key
// answers the message it made, in its current state, before any state
// check.
//
// Every attempt that reaches the conversation is measured and logged once
// (admission_timing.go).
func (s *Service) SendMessage(ctx context.Context, request SendRequest) (Message, error) {
	if err := request.normalize(); err != nil {
		return Message{}, err
	}
	timing := newAdmissionTiming(time.Now())
	fingerprint := withClientRef(messageFingerprint(request.To, request.Delivery, request.Text, request.Attachments), request.ClientRef)
	loading := time.Now()
	p, err := s.loadConversation(ctx, request.OwnerID, request.ConversationID, false, timing)
	if timing.load == 0 {
		timing.load = since(loading) // read from the store: no runner queue
	}
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.logAdmission(request.ConversationID, timing, err, true)
		}
		return Message{}, err
	}
	if p.ServiceControlled {
		s.logAdmission(p.ID, timing, ErrUnavailable, true)
		return Message{}, ErrUnavailable
	}
	if p.Status.Terminal() {
		timing.kind = admissionTerminal
		lookup := time.Now()
		m, found, err := s.replayStoredKey(ctx, p, request.IdempotencyKey, fingerprint)
		timing.keyLookup = since(lookup)
		if err == nil && !found {
			err = ErrStopped
		}
		timing.messageID = m.ID
		s.logAdmission(p.ID, timing, err, true)
		return m, err
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		s.logAdmission(p.ID, timing, err, true)
		return Message{}, err
	}
	// The command hands its message over a channel: a caller that stopped
	// waiting never reads what the runner may still be writing.
	answer := make(chan Message, 1)
	var started atomic.Bool
	timing.posted = time.Now()
	err = r.call(ctx, func() error {
		// From here the runner owns timing; the record is written here, also
		// for a command that runs after its caller gave up.
		started.Store(true)
		timing.sendQueue = since(timing.posted)
		r.admission = timing
		m, sendErr := r.sendMessage(request, fingerprint)
		r.admission = nil
		if m.ID != "" {
			timing.messageID = m.ID
		}
		s.logAdmission(p.ID, timing, sendErr, ctx.Err() == nil)
		answer <- m
		return sendErr
	})
	if !commandAnswered(err) {
		if !started.Load() {
			// The command had not run: its caller left, or the runner ended
			// first. Only what the caller measured is known here. A command
			// that runs after its caller left writes a second, late record
			// (caller_waiting=false).
			gone := ctx.Err() != nil
			kind := admissionRunnerStopped
			if gone {
				kind = admissionCallerTimeout
			}
			unrun := &admissionTiming{start: timing.start, loadQueue: timing.loadQueue, load: timing.load, kind: kind}
			s.logAdmission(p.ID, unrun, err, !gone)
		}
		return Message{}, err
	}
	return <-answer, err
}

// Message returns one message in its current, stored state: the stored
// conversation is the confirmed state, so the runner is not asked.
func (s *Service) Message(ctx context.Context, ownerID, conversationID, messageID string) (Message, error) {
	p, err := s.load(ctx, ownerID, conversationID)
	if err != nil {
		return Message{}, err
	}
	m, found, err := s.storedMessage(ctx, p, messageID)
	if err == nil && !found {
		err = ErrNotFound
	}
	return m, err
}

// EditRequest replaces the content of one accepted message whose revision
// is ExpectedRevision.
type EditRequest struct {
	OwnerID          string
	ConversationID   string
	MessageID        string
	Text             string
	ExpectedRevision int
}

// valid: Text is the new user text (an edit changes the text
// only; the files of the current version stay, their block added again).
func (request EditRequest) valid() bool {
	return strings.TrimSpace(request.Text) != "" && utf8.RuneCountInString(request.Text) <= maxUserInputChars && request.ExpectedRevision >= 1
}

// EditMessage replaces the content of an accepted message. A message that
// is sending or finished answers ErrMessageNotPending, a stale revision
// ErrRevisionConflict, each with the current message.
func (s *Service) EditMessage(ctx context.Context, request EditRequest) (Message, error) {
	if !request.valid() {
		return Message{}, ErrInvalidInput
	}
	return s.changeMessage(ctx, request.OwnerID, request.ConversationID, request.MessageID, func(r *runner) (Message, error) {
		return r.editMessage(request)
	})
}

// CancelMessage cancels an accepted message. A message that is sending or
// finished answers ErrMessageNotPending with the current message.
func (s *Service) CancelMessage(ctx context.Context, ownerID, conversationID, messageID string) (Message, error) {
	return s.changeMessage(ctx, ownerID, conversationID, messageID, func(r *runner) (Message, error) {
		return r.cancelMessage(messageID)
	})
}

func (s *Service) changeMessage(ctx context.Context, ownerID, conversationID, messageID string, change func(*runner) (Message, error)) (Message, error) {
	p, err := s.load(ctx, ownerID, conversationID)
	if err != nil {
		return Message{}, err
	}
	if p.ServiceControlled {
		return Message{}, ErrUnavailable
	}
	if p.Status.Terminal() {
		m, found, err := s.storedMessage(ctx, p, messageID)
		switch {
		case err != nil:
			return Message{}, err
		case !found:
			return Message{}, ErrNotFound
		}
		return m, ErrMessageNotPending
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return Message{}, err
	}
	var m Message
	err = r.call(ctx, func() error {
		var changeErr error
		m, changeErr = change(r)
		return changeErr
	})
	return m, err
}
