package conversation

import (
	"context"
	"errors"
	"slices"
	"time"
)

// confirmMemory makes sure the runner's memory is the stored state before
// a message command reads or changes it: what an unconfirmed save left in
// memory is never answered. A stale outbox alone is stored state (its
// events are stored); the next write trims it. A save that succeeded may
// have run actions that changed memory again and failed to store it (a
// wake's sending save): that memory does not answer either.
func (r *runner) confirmMemory() error {
	if r.fenced {
		return ErrConflict
	}
	if r.unconfirmedMemory() {
		r.save()
	}
	switch {
	case r.fenced:
		return ErrConflict
	case r.unconfirmedMemory():
		return ErrUnconfirmed
	}
	return nil
}

// unconfirmedMemory: memory holds state or events the store has not
// confirmed. Events in the stored outbox are confirmed, also while the event
// store does not take them: only events recorded after the stored state are
// not.
func (r *runner) unconfirmedMemory() bool {
	return r.dirty || r.unsynced || r.conv.EventSeq != r.confirmed.EventSeq
}

// sendMessage admits one message on the runner: the payload is stored,
// then the entry and its user.input event are saved together. A key is
// looked up before any admission check, so a repeat answers its message.
func (r *runner) sendMessage(request SendRequest, fingerprint string) (Message, error) {
	return r.sendWithAdmission(request, fingerprint, r.admit)
}

func (r *runner) sendWithAdmission(request SendRequest, fingerprint string, admit func(MessagePayload) (Message, error)) (Message, error) {
	timing := r.admission
	step := time.Now()
	err := r.confirmMemory()
	if timing != nil {
		timing.confirm = since(step)
		// A confirming save is not the admission's own.
		timing.stateWrite, timing.publish, timing.wake = 0, 0, 0
	}
	if err != nil {
		return Message{}, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		m, replayed, err := r.replayKey(ctx, request.IdempotencyKey, fingerprint, admit)
		if replayed {
			if timing != nil {
				timing.kind = admissionReplay
			}
			return m, err
		}
		payload, err := r.newPayload(request, fingerprint)
		if err != nil {
			return Message{}, err
		}
		step = time.Now()
		inserted, err := r.service.repository.InsertMessagePayload(ctx, payload)
		if timing != nil {
			timing.payloadInsert += since(step)
		}
		if err != nil {
			return Message{}, ErrUnconfirmed
		}
		if inserted {
			if timing != nil {
				timing.kind, timing.messageID = admissionNew, payload.MessageID
			}
			return admit(payload)
		}
		// The key names a message stored meanwhile (an attempt whose answer
		// was lost): the next round answers that one.
	}
	return Message{}, ErrUnconfirmed
}

// replayKey answers a key that names a stored payload: its message in its
// current state, or, when the attempt that stored it did not get its
// admission saved, that payload admitted now, with the order and time of
// now. replayed is false when the key names nothing yet.
func (r *runner) replayKey(ctx context.Context, key, fingerprint string, admit func(MessagePayload) (Message, error)) (m Message, replayed bool, err error) {
	step := time.Now()
	command, err := r.service.repository.CommandByKey(ctx, r.conv.ID, key)
	if r.admission != nil {
		r.admission.keyLookup += since(step)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return Message{}, false, nil
	case err != nil:
		return Message{}, true, ErrUnconfirmed
	case command.Payload == nil || command.Payload.Fingerprint != fingerprint:
		return Message{}, true, ErrIdempotencyConflict // another request: also an operation's key
	}
	payload := *command.Payload
	if m, found, err := r.messageView(payload.MessageID); err != nil || found {
		return m, true, err
	}
	m, err = admit(payload)
	return m, true, err
}

// newPayload checks a new message against the bounds of its participant
// and prepares its payload, with a new message ID and reference.
func (r *runner) newPayload(request SendRequest, fingerprint string) (MessagePayload, error) {
	files := attachmentFiles(request.Attachments)
	text := composedText(request.Text, files)
	if err := r.admissible(request.To, len(text)); err != nil {
		return MessagePayload{}, err
	}
	if err := r.commandAdmissible(request.To, text); err != nil {
		return MessagePayload{}, err
	}
	if err := r.interruptAdmissible(request.To, request.Delivery); err != nil {
		return MessagePayload{}, err
	}
	if r.encodedSize(request.To, "", text) > liveInputLimit {
		return MessagePayload{}, ErrMessageTooLarge
	}
	ref, err := randomHex(payloadRefBytes)
	if err != nil {
		return MessagePayload{}, ErrUnconfirmed
	}
	return MessagePayload{ConversationID: r.conv.ID, MessageID: newMessageID(), Ref: ref, To: request.To, Delivery: request.Delivery,
		Text: text, Files: files, FromWeb: request.FromWeb, IdempotencyKey: request.IdempotencyKey, Fingerprint: fingerprint, ClientRef: request.ClientRef, Question: request.question, About: request.about,
		CreatedAt: r.now()}, nil
}

// payloadRefBytes is the size of a payload's random reference.
const payloadRefBytes = 8

// admissible applies the admission checks of a new message to role.
func (r *runner) admissible(to Role, size int) error {
	a := r.conv.Participant(to)
	switch {
	case r.service.inputPaused(r.conv.SessionID):
		return ErrSandboxClosing
	case a == nil:
		return ErrInvalidInput // no such participant (a peer of a one-participant conversation)
	case r.closing() || a.State == AgentStopped:
		return ErrStopped
	case r.conv.Status != StatusActive && r.conv.Status != StatusProvisioning:
		return ErrUnavailable // a message waits while the sandbox provisions
	case r.backlogged.Load() || r.finishedCount() >= finishedAdmission:
		return ErrBacklog
	}
	count, bytes := r.unconfirmedSize(to)
	if count >= inboxMessages || bytes+size > inboxBytes {
		return ErrInboxFull
	}
	return nil
}

// unconfirmedSize counts the messages to role without an outcome and their
// content.
func (r *runner) unconfirmedSize(role Role) (count, bytes int) {
	for _, entry := range r.conv.Inbox {
		if entry.To == role {
			count++
			bytes += entry.Bytes
		}
	}
	return count, bytes
}

// entry returns the inbox entry of a message, nil when it has none.
func (r *runner) entry(messageID string) *InboxEntry {
	for index := range r.conv.Inbox {
		if r.conv.Inbox[index].ID == messageID {
			return &r.conv.Inbox[index]
		}
	}
	return nil
}

// admit saves the entry of a stored payload, with its user.input event, and
// then wakes the participant.
func (r *runner) admit(payload MessagePayload) (Message, error) {
	return r.admitWith(payload, nil)
}

func (r *runner) admitWith(payload MessagePayload, register func()) (Message, error) {
	if err := r.admissible(payload.To, payload.size()); err != nil {
		return Message{}, err
	}
	if err := r.commandAdmissible(payload.To, payload.Text); err != nil {
		return Message{}, err // a payload an earlier version stored
	}
	if err := r.interruptAdmissible(payload.To, payload.Delivery); err != nil {
		return Message{}, err
	}
	if register != nil {
		register()
	}
	r.conv.MessageSeq++
	entry := InboxEntry{ID: payload.MessageID, To: payload.To, Seq: r.conv.MessageSeq, State: MessageAccepted, Revision: 1,
		PayloadRef: payload.Ref, Delivery: payload.Delivery, ClientRef: payload.ClientRef, Bytes: payload.size(), AcceptedAt: r.now()}
	r.conv.Inbox = append(r.conv.Inbox, entry)
	// User input lets both agents write at the full rate again.
	for index := range r.conv.Participants {
		r.conv.Participants[index].PeerSends = nil
	}
	r.touch()
	data := map[string]any{"message_id": entry.ID, "to": string(entry.To), "text": payload.Text, "delivery": entry.Delivery}
	if payload.FromWeb {
		data["from_web"] = true
	}
	if payload.ClientRef != "" {
		data["client_ref"] = payload.ClientRef
	}
	if payload.Question != 0 {
		data["question_id"] = payload.Question
	}
	if files := attachmentData(payload.Files); files != nil {
		data["attachments"] = files
	}
	r.record(EventUserInput, payload.To, data)
	if payload.About != nil {
		r.amendEvent(func(event *Event) { event.About = payload.About })
	}
	if r.admissionRecoveryRequired(payload.To) {
		// The sandbox will not start the participant: the message gets its
		// outcome now, in the same save, instead of a wait.
		r.failEntry(entry.ID, MessageFailed, reasonRecoveryRequired)
		return r.admitted(entry.ID)
	}
	if entry.Delivery == DeliveryInterrupt {
		// In this save: the cancel, and the turn the message waits out.
		target := r.openInterruptCancel(entry.To, entry.ID)
		if target != nil {
			stored := r.entry(entry.ID)
			stored.AfterTurn, stored.AfterGeneration = *target.TargetTurnID, target.Generation
		}
	}
	// The participant is woken by the save that stores the entry: this one,
	// or after a failure the later one that does.
	r.afterSave(func() { r.wake(entry.To, false) })
	if err := r.save(); err != nil {
		if errors.Is(err, ErrConflict) {
			return Message{}, err
		}
		// Kept in memory and stored by a later save; until then the
		// outcome of this command is unknown: a repeat with the key tells.
		return Message{}, ErrUnconfirmed
	}
	if r.entry(entry.ID) == nil {
		// Its wake already gave it an outcome (a start the sandbox refused):
		// that outcome is answered once stored, never the accepted copy.
		return r.admitted(entry.ID)
	}
	m := entry.view(r.conv.ID)
	m.Text, m.Attachments = payload.Text, payload.contentFiles()
	return m, nil
}

// admitted saves and answers a message that got its outcome during its
// admission. An outcome the store has not confirmed is not answered.
func (r *runner) admitted(messageID string) (Message, error) {
	if r.unconfirmedMemory() {
		if err := r.save(); err != nil {
			if errors.Is(err, ErrConflict) {
				return Message{}, err
			}
			return Message{}, ErrUnconfirmed
		}
		if r.unconfirmedMemory() {
			return Message{}, ErrUnconfirmed
		}
	}
	m, found, err := r.messageView(messageID)
	if err != nil || !found {
		return Message{}, ErrUnconfirmed
	}
	return m, nil
}

// wake makes a participant take its accepted messages: a resumed process
// for an idle one, one new attempt for an unavailable one when the user
// addresses it, the next send for a live one.
func (r *runner) wake(role Role, fromPeer bool) {
	a := r.conv.Participant(role)
	switch a.State {
	case AgentIdle:
		r.startAgent(role, true, AgentStarting, startReason(a))
	case AgentUnavailable:
		if !fromPeer {
			a.Restarts = nil
			r.startAgent(role, true, AgentStarting, startReason(a))
		}
	default:
		r.pump(role)
	}
}

// wakeOwed starts a participant whose stored inbox holds messages it can
// take only with a new process: the wake of their admission may not have run
// (a Manager that ended after the admission's save), or the start owed
// behind an ending process was memory only. An idle participant is resumed;
// an unavailable one makes one new attempt for an accepted user message
// (partner messages to it are refused). A participant whose process may
// still exist or is ending gets there first; the next call starts it.
func (r *runner) wakeOwed() {
	if r.fenced || r.closing() || r.conv.Status != StatusActive || r.conv.StopStatus != "" {
		return
	}
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		if r.halfStarts[role.index()] || a.Ending != nil || len(a.Retiring) > 0 {
			continue
		}
		switch {
		case a.State == AgentIdle && r.hasAccepted(role):
			r.startAgent(role, true, AgentStarting, startReason(a))
		case a.State == AgentUnavailable && slices.ContainsFunc(r.conv.Inbox, func(e InboxEntry) bool {
			return e.To == role && e.State == MessageAccepted && !e.agentMessage()
		}):
			a.Restarts = nil
			r.startAgent(role, true, AgentStarting, startReason(a))
		}
	}
}
