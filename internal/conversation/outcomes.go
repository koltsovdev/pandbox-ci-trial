package conversation

import (
	"context"
	"errors"
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// delivered finishes a message its provider confirmed, and sends the next.
func (r *runner) delivered(entry *InboxEntry, turn string) {
	role := entry.To
	m := r.finish(entry, MessageDelivered, "")
	now := r.now()
	m.DeliveredAt = &now
	a := r.conv.Participant(role)
	if a.Spec.Kind == agents.Codex {
		r.controlledStarted(a, m.ID, turn)
	}
	data := map[string]any{"message_id": m.ID, "to": string(role)}
	if turn != "" {
		m.TurnID = &turn
		data["turn_id"] = turn
	}
	r.storeFinished(m)
	r.record(EventMessageDelivered, role, data)
	r.pump(role)
}

// requeue puts a sending message back: it definitely did not reach the
// process. Past maxRequeues it fails.
func (r *runner) requeue(entry *InboxEntry, reason string) {
	entry.Requeues++
	if role := entry.To; entry.Requeues > maxRequeues {
		r.failEntry(entry.ID, MessageFailed, "delivery_failed")
		r.pump(role)
		return
	}
	entry.State, entry.Send, entry.SentAt, entry.ReceivedAt, entry.StalledSince, entry.WriteAttempts = MessageAccepted, nil, nil, nil, nil, 0
	r.dirty = true
	r.record(EventMessageRequeued, entry.To, map[string]any{"message_id": entry.ID, "to": string(entry.To), "reason": reason})
	r.pump(entry.To)
}

// unknown finishes a message that may have reached its process: it is
// never sent again.
func (r *runner) unknown(entry *InboxEntry, reason string) {
	role := entry.To
	m := r.finish(entry, MessageUnknown, reason)
	r.storeFinished(m)
	r.record(EventMessageUnknown, role, map[string]any{"message_id": m.ID, "to": string(role), "reason": reason})
	r.pump(role)
}

// failEntry finishes a message that definitely did not reach a process
// (failed, or canceled before it was sent), with message.dropped; the
// partner that sent it learns it will not arrive.
func (r *runner) failEntry(messageID, state, reason string) {
	entry := r.entry(messageID)
	if entry == nil {
		return
	}
	from, role := entry.From, entry.To
	m := r.finish(entry, state, reason)
	r.storeFinished(m)
	r.record(EventMessageDropped, role, map[string]any{"message_id": m.ID, "to": string(role), "reason": reason})
	if from != "" {
		r.noticeDropped(from, 1, reason)
	}
}

// failAccepted fails every accepted message to role (a stop, an
// unavailable participant).
func (r *runner) failAccepted(role Role, reason string) {
	var ids []string
	for _, entry := range r.conv.Inbox {
		if entry.To == role && entry.State == MessageAccepted {
			ids = append(ids, entry.ID)
		}
	}
	senders := map[Role]int{}
	for _, id := range ids {
		entry := r.entry(id)
		from := entry.From
		m := r.finish(entry, MessageFailed, reason)
		r.storeFinished(m)
		r.record(EventMessageDropped, role, map[string]any{"message_id": m.ID, "to": string(role), "reason": reason})
		if from != "" {
			senders[from]++
		}
	}
	for sender, count := range senders {
		r.noticeDropped(sender, count, reason)
	}
}

// endSending settles role's messages sending to the process of generation
// once its end is applied: one that was never written goes back to the
// inbox; one that may have been written is unknown.
func (r *runner) endSending(role Role, generation int, reason string) {
	live := r.live[role.index()]
	for {
		entry := r.sending(role)
		if entry == nil || entry.Send.Generation != generation {
			return
		}
		if live != nil && live.unwritten[entry.ID] {
			delete(live.unwritten, entry.ID)
			entry.Requeues-- // never written: not a failed delivery
			r.requeue(entry, "process_ended")
			continue
		}
		r.unknown(entry, reason)
	}
}

// hasAccepted reports messages to role waiting for its next process.
func (r *runner) hasAccepted(role Role) bool {
	return slices.ContainsFunc(r.conv.Inbox, func(e InboxEntry) bool { return e.To == role && e.State == MessageAccepted })
}

// finish moves an entry out of the inbox into Finished as its outcome; the
// caller completes the outcome and stores it (storeFinished) in the same
// transition, with its event.
func (r *runner) finish(entry *InboxEntry, state, reason string) Message {
	m := entry.view(r.conv.ID)
	m.State = state
	if reason != "" {
		m.StateReason = &reason
	}
	now := r.now()
	m.FinishedAt = &now
	r.controlledInputEnded(m.ID, state, reason)
	index := slices.IndexFunc(r.conv.Inbox, func(e InboxEntry) bool { return e.ID == entry.ID })
	r.conv.Inbox = slices.Delete(r.conv.Inbox, index, index+1)
	r.dirty = true
	return m
}

func (r *runner) storeFinished(m Message) {
	r.conv.Finished = append(r.conv.Finished, m)
}

// archive stores the outcomes in Finished and FinishedOperations (each
// once) and drops from them the ones confirmed stored; a failed insert
// stays for the next attempt.
func (r *runner) archive() {
	if (len(r.conv.Finished) == 0 && len(r.conv.FinishedOperations) == 0) || r.fenced || r.unpersisted() {
		return // only stored outcomes are archived
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	archived := 0
	for _, m := range r.conv.Finished {
		if err := r.service.repository.InsertMessageOutcome(ctx, m); err != nil {
			if errors.Is(err, ErrConflict) {
				r.service.logger.Error("conversation message outcome differs from its archived copy", "conversation_id", r.conv.ID, "message_id", m.ID)
			}
			break
		}
		archived++
	}
	operations := 0
	for _, o := range r.conv.FinishedOperations {
		if err := r.service.repository.InsertOperationOutcome(ctx, o); err != nil {
			if errors.Is(err, ErrConflict) {
				r.service.logger.Error("conversation operation outcome differs from its archived copy", "conversation_id", r.conv.ID, "operation_id", o.ID)
			}
			break
		}
		operations++
	}
	if archived > 0 || operations > 0 {
		r.conv.Finished = slices.Clone(r.conv.Finished[archived:])
		r.conv.FinishedOperations = slices.Clone(r.conv.FinishedOperations[operations:])
		r.dirty = true
		r.save()
	}
}

// settleInbox gives every message still in the inbox of an ending
// conversation its outcome (each participant's own end normally did).
func (r *runner) settleInbox() {
	for _, role := range r.conv.Roles() {
		if entry := r.sending(role); entry != nil {
			r.endSending(role, entry.Send.Generation, ReasonProcessStopped)
		}
		r.failAccepted(role, "conversation_stopped")
	}
}
