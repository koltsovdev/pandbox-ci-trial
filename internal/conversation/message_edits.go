package conversation

import (
	"context"
	"errors"
)

// editMessage stores the new content first, then switches the entry to it
// in the conversation's save, with message.edited.
func (r *runner) editMessage(request EditRequest) (Message, error) {
	messageID := request.MessageID
	entry, err := r.pendingEntry(messageID)
	if err != nil {
		return r.refusedChange(messageID, err)
	}
	if entry.Revision != request.ExpectedRevision {
		return r.refusedChange(messageID, ErrRevisionConflict)
	}
	if r.backlogged.Load() {
		// Its event carries the text: it waits for the outbox like a send.
		return Message{}, ErrBacklog
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	// An edit changes the user's text only. The files of the
	// current version stay (read from its stored payload, never from the
	// sandbox), and their block is added to the new text once: the request
	// text is the user's, never parsed for an earlier block.
	current, err := r.service.repository.MessagePayload(ctx, r.conv.ID, entry.ID, entry.PayloadRef)
	if err != nil {
		return Message{}, ErrUnconfirmed
	}
	files := current.contentFiles()
	text := composedText(request.Text, files)
	if entry.Outside != nil {
		// A message from another sandbox keeps V1's label of its source.
		text = outsideLabel(*entry.Outside) + "\n" + text
	}
	if r.encodedSize(entry.To, entry.From, text) > liveInputLimit {
		return Message{}, ErrMessageTooLarge
	}
	if err := r.commandAdmissible(entry.To, text); !entry.agentMessage() && err != nil {
		return Message{}, err
	}
	ref, err := randomHex(payloadRefBytes)
	if err != nil {
		return Message{}, ErrUnconfirmed
	}
	payload := MessagePayload{ConversationID: r.conv.ID, MessageID: entry.ID, Ref: ref, To: entry.To, From: entry.From, Delivery: entry.Delivery, Text: text,
		Files: files, FromWeb: current.FromWeb, ClientRef: entry.ClientRef, CreatedAt: r.now(), Outside: entry.Outside}
	if inserted, err := r.service.repository.InsertMessagePayload(ctx, payload); err != nil || !inserted {
		return Message{}, ErrUnconfirmed
	}
	stored := r.entry(messageID)
	stored.Revision++
	stored.PayloadRef, stored.Bytes = ref, payload.size()
	data := map[string]any{"message_id": stored.ID, "revision": stored.Revision, "text": text}
	if files := attachmentData(files); files != nil {
		data["attachments"] = files // the files kept; absent: it has none
	}
	r.record(EventMessageEdited, stored.To, data)
	if err := r.save(); err != nil {
		return Message{}, ErrUnconfirmed
	}
	m := stored.view(r.conv.ID)
	m.Text, m.Attachments = text, payload.contentFiles()
	return m, nil
}

// cancelMessage gives up an accepted message: canceled, never sent.
func (r *runner) cancelMessage(messageID string) (Message, error) {
	entry, err := r.pendingEntry(messageID)
	if err != nil {
		return r.refusedChange(messageID, err)
	}
	r.failEntry(entry.ID, MessageCanceled, "canceled")
	if err := r.save(); err != nil {
		return Message{}, ErrUnconfirmed
	}
	m, _, err := r.messageView(messageID)
	return m, err
}

// refusedChange answers an edit or cancel that changed nothing: a refusal
// about the message (not pending, a stale revision) comes with the message
// as stored, with its content, so its state tells what happened.
func (r *runner) refusedChange(messageID string, refusal error) (Message, error) {
	if !errors.Is(refusal, ErrMessageNotPending) && !errors.Is(refusal, ErrRevisionConflict) {
		return Message{}, refusal
	}
	m, found, err := r.messageView(messageID)
	switch {
	case err != nil:
		return Message{}, err
	case !found:
		return Message{}, ErrNotFound
	}
	return m, refusal
}

// pendingEntry returns the stored state of an accepted message that a
// command may change, or why it may not.
func (r *runner) pendingEntry(messageID string) (InboxEntry, error) {
	if err := r.confirmMemory(); err != nil {
		return InboxEntry{}, err
	}
	if entry := r.entry(messageID); entry != nil {
		if entry.State != MessageAccepted {
			return *entry, ErrMessageNotPending
		}
		return *entry, nil
	}
	if _, found, err := r.messageView(messageID); err != nil {
		return InboxEntry{}, err
	} else if !found {
		return InboxEntry{}, ErrNotFound
	}
	return InboxEntry{}, ErrMessageNotPending
}
