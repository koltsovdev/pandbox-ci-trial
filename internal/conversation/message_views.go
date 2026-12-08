package conversation

import (
	"context"
	"errors"
)

// messagesRemoved reports a conversation whose message set the history
// limit removed: by the state read, or, when a part of the set was not
// found or not read, by the state read again (the removal may have begun
// since). A removed set has a final answer: nothing, never a retryable
// failure.
func (s *Service) messagesRemoved(ctx context.Context, p Conversation, again bool) bool {
	if p.MessagesRemovedAt != nil {
		return true
	}
	if !again {
		return false
	}
	stored, err := s.repository.ConversationByID(ctx, p.ID)
	return err == nil && stored.MessagesRemovedAt != nil
}

// replayStoredKey answers a repeated key of an ended conversation from the
// store; after its message set was removed, the key names nothing (the
// caller answers that the conversation ended).
func (s *Service) replayStoredKey(ctx context.Context, p Conversation, key, fingerprint string) (Message, bool, error) {
	if s.messagesRemoved(ctx, p, false) {
		return Message{}, false, nil
	}
	command, err := s.repository.CommandByKey(ctx, p.ID, key)
	switch {
	case errors.Is(err, ErrNotFound):
		return Message{}, false, nil
	case err != nil && s.messagesRemoved(ctx, p, true):
		return Message{}, false, nil
	case err != nil:
		return Message{}, false, ErrUnconfirmed
	case command.Payload == nil || command.Payload.Fingerprint != fingerprint:
		return Message{}, false, ErrIdempotencyConflict // another request: also an operation's key
	}
	return s.storedMessage(ctx, p, command.Payload.MessageID)
}

// storedMessage reads a message of a stored conversation: its entry, its
// outcome not archived yet, or its archived outcome; with its content. A
// removed message set has none.
func (s *Service) storedMessage(ctx context.Context, p Conversation, messageID string) (Message, bool, error) {
	if s.messagesRemoved(ctx, p, false) {
		return Message{}, false, nil
	}
	m, found := p.storedView(messageID)
	if !found {
		outcome, err := s.repository.MessageOutcome(ctx, p.ID, messageID)
		switch {
		case errors.Is(err, ErrNotFound):
			return Message{}, false, nil
		case err != nil && s.messagesRemoved(ctx, p, true):
			return Message{}, false, nil
		case err != nil:
			return Message{}, false, ErrUnconfirmed
		}
		m = outcome
	}
	m, found, err := s.withContent(ctx, m)
	if err != nil && s.messagesRemoved(ctx, p, true) {
		return Message{}, false, nil // its payload went with the set
	}
	return m, found, err
}

// storedView finds a message in the conversation document.
func (p Conversation) storedView(messageID string) (Message, bool) {
	for _, entry := range p.Inbox {
		if entry.ID == messageID {
			return entry.view(p.ID), true
		}
	}
	for _, m := range p.Finished {
		if m.ID == messageID {
			return cloneMessages([]Message{m})[0], true
		}
	}
	return Message{}, false
}

// withContent completes a message view with the text of its payload.
func (s *Service) withContent(ctx context.Context, m Message) (Message, bool, error) {
	payload, err := s.repository.MessagePayload(ctx, m.ConversationID, m.ID, m.PayloadRef)
	if err != nil {
		return Message{}, false, ErrUnconfirmed
	}
	m.Text, m.Attachments = payload.Text, payload.contentFiles()
	return m, true, nil
}

// messageView reads one message from the stored state of a running
// conversation (never from unsaved memory), with its content.
func (r *runner) messageView(messageID string) (Message, bool, error) {
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	return r.service.storedMessage(ctx, r.confirmed, messageID)
}
