package conversation

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// pump hands role's next accepted message to its process. One message is
// in flight per participant: the next waits until the provider confirmed
// the one sending, or it got an outcome. The payload is read before the
// sending save, so a failed read changes nothing; the save stores the
// write it makes (SendDescriptor) before any byte reaches the process.
func (r *runner) pump(role Role) {
	if r.applying {
		r.afterSave(func() { r.pump(role) })
		return
	}
	// An operation goes first: whatever settled a message may let it go.
	r.dispatchOperations(role)
	a, live := r.conv.Participant(role), r.live[role.index()]
	if r.fenced || r.closing() || a == nil || !a.accepting() || a.Ending != nil || a.ProcessEnded ||
		live == nil || live.generation != a.Generation || r.sending(role) != nil {
		return
	}
	if r.inputWaits(role) {
		return // tried again after the backoff (housekeeping), on a turn start or end, or by the next process
	}
	entry := r.nextEntry(role)
	if entry == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	payload, err := r.service.repository.MessagePayload(ctx, r.conv.ID, entry.ID, entry.PayloadRef)
	cancel()
	if err != nil {
		r.service.logger.Warn("conversation message content could not be read; retrying", "conversation_id", r.conv.ID, "message_id", entry.ID, "error", err)
		return
	}
	send := r.reserveSend(role, entry, payload)
	data := r.encode(payload, *send)
	send.Digest = digestOf(data)
	r.markSending(role, entry, send)
	id := entry.ID
	// Written once this save (or, after a failure, a later one) stored it.
	r.afterSave(func() { r.writeEntry(role, id, data) })
	r.save()
}

// reserveSend is the write role's message entry makes now, with the
// request ID (Codex) and the input sequence it reserves: a steer into the
// turn input goes to, a turn start when none runs, a Claude user message.
func (r *runner) reserveSend(role Role, entry *InboxEntry, payload MessagePayload) *SendDescriptor {
	a := r.conv.Participant(role)
	send := &SendDescriptor{Encoder: encoderV1, ClientMessageID: entry.ID, NativeConversationID: a.ConversationID, Generation: a.Generation, ExecutionID: a.ExecutionID,
		Revision: entry.Revision, PayloadRef: entry.PayloadRef, Attempt: entry.Requeues + 1}
	target := r.dispatchTarget(role)
	switch {
	case a.Spec.Kind == agents.Codex && target != "":
		send.Method, send.TargetTurn = "turn/steer", target
	case a.Spec.Kind == agents.Codex:
		send.Method = "turn/start"
	default:
		send.Method, send.Priority = "user", "next"
	}
	if a.Spec.Kind == agents.Codex {
		a.RPCNext++
		send.RPCID = a.RPCNext
	}
	if payload.From != "" {
		send.SenderLabel = senderLabel(r.conv.Participant(payload.From).Spec.Kind, payload.From)
	}
	a.InputNext++
	send.InputSeq = a.InputNext
	return send
}

// markSending makes entry role's message in flight, written by send: a
// partner message counts toward its sender's messages_per_minute, and its
// bytes wait for the save that stores it.
func (r *runner) markSending(role Role, entry *InboxEntry, send *SendDescriptor) {
	now := r.now()
	entry.State, entry.Send, entry.SentAt, entry.WriteAttempts = MessageSending, send, &now, 1
	if entry.agentMessage() && !entry.RateCounted {
		r.countSend(entry, now)
	}
	r.live[role.index()].unwritten[entry.ID] = true
	r.record(EventMessageSending, role, map[string]any{"message_id": entry.ID, "to": string(role), "generation": send.Generation})
}

// nextEntry is the oldest accepted message to role that may leave now: a
// partner message waits for its sender's messages_per_minute, and a user
// message may overtake it then; an interrupt message waits out the turn it
// interrupts, and every later message waits behind it.
func (r *runner) nextEntry(role Role) *InboxEntry {
	waiting := false
	now := r.service.now() // one instant for the whole scan: see recentPeerSends
	for index := range r.conv.Inbox {
		entry := &r.conv.Inbox[index]
		if entry.To != role || entry.State != MessageAccepted {
			continue
		}
		if entry.agentMessage() && !entry.RateCounted && len(r.recentSendsOf(entry, now)) >= messagesPerMinute {
			waiting = true
			continue
		}
		if !r.turnWaitedOut(entry) {
			return nil // an interrupt message waits out its turn; the later ones wait behind it
		}
		return entry
	}
	if waiting {
		r.armRate(role)
	}
	return nil
}

// sending is role's message in flight, nil when none is.
func (r *runner) sending(role Role) *InboxEntry {
	for index := range r.conv.Inbox {
		if entry := &r.conv.Inbox[index]; entry.To == role && entry.State == MessageSending {
			return entry
		}
	}
	return nil
}

// writeEntry writes a sending message once its save is confirmed. A
// definite non-write puts it back without spending its delivery budget: a
// closed stdin waits for the process's end and the next process, any other
// is written again after a backoff (never at once, in the same save). Any
// other failure leaves it sending: its process's output or end tells.
func (r *runner) writeEntry(role Role, id string, data []byte) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	entry := r.entry(id)
	if entry == nil || entry.State != MessageSending || live == nil || !live.unwritten[id] {
		return
	}
	if r.fenced || r.closing() || a.Ending != nil || a.ProcessEnded || entry.Send.Generation != a.Generation || live.generation != a.Generation {
		// Not written: its process changed or is ending.
		delete(live.unwritten, id)
		r.batch(func() { r.requeue(entry, "process_changed") })
		return
	}
	if r.inputHeld(role) != "" {
		// Not written: an operation accepted since its sending save holds
		// the input. It goes back without spending its budget.
		delete(live.unwritten, id)
		r.batch(func() {
			entry.Requeues--
			r.requeue(entry, "operation_pending")
		})
		return
	}
	_, err := r.writeInput(role, entry.Send.InputSeq, data, true)
	delete(live.unwritten, id)
	r.stallEnds(entry) // handed over: its wait for a receipt starts now
	switch {
	case err == nil:
		live.writeRetries = 0
	case errors.Is(err, execution.ErrInputNotDelivered):
		// The first write of its sequence wrote nothing: none came before.
		r.notWritten(role, id, err)
	default:
		// It may have reached the process: it stays sending, and a
		// sequenced write is repeated (the runtime writes it at most once).
		r.service.logger.Warn("conversation message write is unconfirmed", "conversation_id", r.conv.ID, "role", role, "message_id", id, "error", err)
		if errors.Is(err, execution.ErrInputClosed) {
			live.inputClosed = true
		}
		r.unresolved(role, id)
	}
}

// writeInput writes a message's bytes to role's process: sequenced, so a
// repeat after a lost answer writes them at most once, or plain on a
// runtime without sequenced input, only as the first write of the sequence
// (a plain write cannot be repeated safely).
// written: this call wrote the bytes (not an earlier one).
func (r *runner) writeInput(role Role, seq int64, data []byte, first bool) (written bool, err error) {
	if r.fenced {
		return false, ErrConflict // another owner runs the process now
	}
	a, live := r.conv.Participant(role), r.live[role.index()]
	r.workMayStart(role) // input handed over may start a turn
	ctx, cancel := context.WithTimeout(r.ctx, inputTimeout)
	defer cancel()
	if !live.plainInput {
		written, err := r.service.executions.InputOnce(ctx, r.conv.OwnerID, a.ExecutionID, seq, data)
		if !errors.Is(err, execution.ErrInputOnceUnsupported) {
			return written, err
		}
		live.plainInput = true // a runtime from before sequenced input; this call wrote nothing
	}
	if !first {
		return false, execution.ErrInputOnceUnsupported
	}
	err = r.service.executions.Input(ctx, r.conv.OwnerID, a.ExecutionID, data)
	return err == nil, err
}

// notWritten puts back a sending message that certainly was not written,
// without spending its delivery budget: a closed stdin waits for the
// process's end and the next process, any other refusal is written again
// after a backoff (never at once, in the same save), under a new sequence.
func (r *runner) notWritten(role Role, id string, err error) {
	live, reason := r.live[role.index()], "input_refused"
	if errors.Is(err, execution.ErrInputClosed) {
		live.inputClosed, reason = true, "input_closed"
	} else {
		live.writeRetries++
		live.writeRetryAt = r.service.now().Add(blockedBackoff(live.writeRetries))
	}
	if live.unresolvedID == id {
		live.unresolvedID = ""
	}
	r.batch(func() {
		if entry := r.entry(id); entry != nil && entry.State == MessageSending {
			entry.Requeues-- // never written: not a failed delivery
			r.requeue(entry, reason)
		}
	})
}

// unresolved marks role's sending message id as one whose write may or may
// not have happened; resolveSending writes it again after a backoff.
func (r *runner) unresolved(role Role, id string) {
	live := r.live[role.index()]
	if live.plainInput {
		return // nothing can resolve it: it waits for a receipt or retirement
	}
	if live.unresolvedID != id {
		live.unresolvedID, live.resolveTries = id, 0
	}
	live.resolveTries++
	live.resolveAt = r.service.now().Add(blockedBackoff(live.resolveTries))
}

// resolveSending writes again role's sending message whose write may not
// have happened: its answer was lost, or a Manager restart lost what V1
// knew. The runtime writes a sequence at most once, so the repeat finds the
// earlier write or makes it now. Only the runtime's not_attempted puts the
// message back; anything else keeps it sending (the provider's receipt, the
// process's end or the retirement settles it). The repeat is exactly the
// stored write: the same sequence and the same bytes, or none.
func (r *runner) resolveSending(role Role) {
	entry := r.resolvable(role)
	if entry == nil {
		return
	}
	live := r.live[role.index()]
	data, err := r.rebuild(entry)
	switch {
	case errors.Is(err, errNotRebuilt):
		live.unresolvedID = "" // never written otherwise: the retirement settles it
		return
	case err != nil:
		r.service.logger.Warn("conversation message content could not be read; retrying", "conversation_id", r.conv.ID, "message_id", entry.ID, "error", err)
		r.unresolved(role, entry.ID)
		return
	}
	if entry.WriteAttempts >= maxWriteAttempts {
		live.unresolvedID = "" // no more writes: its receipt or the retirement settles it
		return
	}
	saved, err := r.writeAgain(role, entry, data)
	switch {
	case !saved, errors.Is(err, errInputHeld):
		return // nothing written; tried again from a stored state, or once the operation settled
	case err == nil:
		live.unresolvedID = "" // its write began: the provider's receipt confirms it
	case errors.Is(err, execution.ErrInputNotAttempted):
		r.notWritten(role, entry.ID, err)
	case errors.Is(err, execution.ErrInputOnceUnsupported):
		live.unresolvedID = ""
	default:
		r.unresolved(role, entry.ID)
	}
}

// resolvable is role's sending message whose write is unresolved, once its
// backoff has passed and the stored state is the one in memory (its events
// may wait) after its process's backlog was read; nil before.
func (r *runner) resolvable(role Role) *InboxEntry {
	a, live := r.conv.Participant(role), r.live[role.index()]
	entry := r.sending(role)
	if entry == nil || live == nil || live.unresolvedID != entry.ID || r.service.now().Before(live.resolveAt) || r.inputHeld(role) != "" {
		return nil // an operation holds it: resolved once that settled
	}
	if r.fenced || r.closing() || r.applying || r.unconfirmedMemory() || a.Ending != nil || a.ProcessEnded || live.generation != a.Generation ||
		entry.Send.Generation != a.Generation || entry.Send.ExecutionID != a.ExecutionID || !live.caughtUp {
		return nil
	}
	return entry
}

// writeAgain repeats the stored write of role's sending message. This
// write may be the one that reaches the process: its wait for a receipt
// starts again, saved with the attempt before the write. saved: that save
// succeeded, and err is the write's.
func (r *runner) writeAgain(role Role, entry *InboxEntry, data []byte) (saved bool, err error) {
	earlier := entry.StalledSince
	entry.WriteAttempts++
	entry.StalledSince, r.dirty = nil, true
	if r.save() != nil {
		return false, nil
	}
	if r.inputHeld(role) != "" {
		return true, errInputHeld // raised by what that save ran: nothing written
	}
	written, err := r.writeInput(role, entry.Send.InputSeq, data, false)
	if earlier != nil && ((err == nil && !written) || errors.Is(err, execution.ErrInputNotDelivered)) {
		// This call wrote nothing (the runtime replayed its earlier write,
		// or refused before writing): the earlier wait stands. A write this
		// call began and that failed is an error, not this.
		entry.StalledSince, r.dirty = earlier, true
		r.save()
	}
	return true, err
}

// maxWriteAttempts bounds the writes of one sending sequence whose answer
// is not known (the first and its repeats, across Manager restarts): each
// may be the one that reaches the process, so each starts its wait for a
// receipt again.
const maxWriteAttempts = 6
