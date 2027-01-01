package conversation

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// save writes the full conversation state, then stores the events it
// recorded (state before events, so no client sees an event the
// stored state does not reflect). The runner is the only writer and every
// save carries everything. save fails only when the state was not written;
// events that could not be stored yet stay in the outbox and are retried.
// While an output chunk is applied, a save waits for the chunk's own.
func (r *runner) save() error {
	if r.applying {
		r.dirty = true
		return nil
	}
	timing := r.admission
	if !timing.timeSave() {
		timing = nil
	} else {
		defer timing.endSave()
	}
	step := time.Now()
	err := r.writeState()
	if timing != nil {
		timing.stateWrite += since(step)
		step = time.Now()
	}
	if err != nil {
		return err
	}
	r.publish()
	if timing != nil {
		timing.publish += since(step)
	}
	if r.fenced {
		return ErrConflict
	}
	// The links this save made durable in the state are stored now; what
	// the store confirmed leaves the state with one more write (its
	// events, a conflict, after it).
	if r.storeLinks() && r.writeState() == nil {
		r.publish()
	}
	if r.conv.Status.Terminal() && r.outboxStale && len(r.unsent) == 0 {
		// The last events of an ended conversation are stored: one more
		// write empties its outbox, so the runner can end.
		r.writeState()
	}
	step = time.Now()
	r.runSaved()
	if timing != nil {
		timing.wake += since(step)
	}
	return nil
}

// saveIDBytes is the size of one write's random SaveID.
const saveIDBytes = 8

// writeState writes the state with its outbox (the unsent events). A
// definite revision conflict means another Manager owns the conversation:
// this runner stops. An unconfirmed write is resolved by reading the stored
// state back before the next write: its revision and SaveID tell ours, not
// applied, or another owner's.
func (r *runner) writeState() error {
	if r.fenced {
		return ErrConflict
	}
	if !r.eventsAligned {
		// A document of an earlier release may have events stored past its
		// EventSeq: the unsent events move past them first.
		if err := r.alignEvents(); err != nil {
			r.dirty = true
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	if r.unsynced {
		stored, err := r.service.repository.ConversationByID(ctx, r.conv.ID)
		if err != nil {
			r.dirty = true
			r.service.logger.Warn("conversation revision could not be read back", "conversation_id", r.conv.ID, "error", err)
			return err
		}
		switch {
		case stored.Revision == r.conv.Revision && stored.SaveID == r.conv.SaveID:
			r.baseSave = r.conv.SaveID // applied, its acknowledgement lost
			stored.Outbox = nil
			r.confirmStored(stored)
		case stored.Revision == r.conv.Revision-1 && stored.SaveID == r.baseSave:
			r.conv.Revision-- // not applied: the guarded write is retried
		default:
			return r.fence(stored.Revision)
		}
		r.unsynced = false
	} else {
		r.baseSave = r.conv.SaveID
	}
	id, err := randomHex(saveIDBytes)
	if err != nil {
		r.dirty = true
		return err
	}
	// An older Manager can open another record even when this sandbox has
	// a stopped canonical conversation. Preserve both records on forward
	// update. The open claim protects a new canonical claim during this save.
	if r.conv.LaunchSession == "" && r.conv.OpenSession != "" {
		history, err := r.service.repository.ConversationsOn(ctx, r.conv.OwnerID, r.conv.SessionID)
		if err != nil {
			r.dirty = true
			return err
		}
		if !slices.ContainsFunc(history, func(item HistoryConversation) bool { return item.Canonical }) {
			r.conv.LaunchSession = r.conv.SessionID
		}
	}
	r.conv.Revision++
	r.conv.SaveID, r.conv.UpdatedAt, r.conv.OpenSession = id, r.now(), r.conv.claim()
	r.conv.Outbox, r.conv.EventsOrder = slices.Clone(r.unsent), eventsStateFirst
	ok, err := r.service.repository.ReplaceConversation(ctx, r.conv)
	if err == nil && !ok {
		r.conv.Revision--
		r.conv.SaveID = r.baseSave
		return r.fence(0)
	}
	if err != nil {
		// The write may have been applied with its acknowledgement lost: do
		// not guess, read the stored state back before the next write.
		r.dirty, r.unsynced = true, true
		r.service.logger.Warn("conversation state was not persisted", "conversation_id", r.conv.ID, "revision", r.conv.Revision, "error", err)
		return err
	}
	r.baseSave = id
	r.dirty, r.outboxStale = false, false
	r.confirm()
	return nil
}

// fence stops this runner for good: the stored conversation was written by
// someone else (another Manager), so writing over it would lose their state.
func (r *runner) fence(stored int64) error {
	r.fenced, r.dirty = true, false
	r.service.logger.Error("conversation state was changed by another owner; this Manager stops running it", "conversation_id", r.conv.ID,
		"revision", r.conv.Revision, "stored_revision", stored)
	r.cancel()
	return ErrConflict
}

// publish stores the outbox events in order and wakes the event streams.
// A failed insert keeps the rest for the next save (housekeeping retries);
// once events are stored, the outbox of the stored state is stale and is
// trimmed by the next write.
func (r *runner) publish() {
	if len(r.unsent) == 0 {
		return
	}
	stored, size, unread := 0, 0, false
	for _, event := range r.unsent {
		if err := r.insertEvent(event); err != nil {
			if errors.Is(err, ErrConflict) {
				// Another owner numbers this conversation's events. The ones
				// stored before are in the session list's count.
				if unread {
					r.service.notifyConversationActivity(r.conv)
				}
				r.fence(r.conv.Revision)
				return
			}
			r.service.logger.Warn("conversation event was not stored; retrying", "conversation_id", r.conv.ID, "seq", event.Seq, "type", event.Type, "error", err)
			break
		}
		stored++
		unread = unread || event.CountsAsUnread()
		size += eventSize(event)
		r.storedSeq = max(r.storedSeq, event.Seq)
		r.auditSandboxMessageOutcome(event)
	}
	if stored == 0 {
		return
	}
	r.unsent = slices.Clone(r.unsent[stored:])
	r.sizeOutbox(-size)
	r.outboxStale = true
	r.service.notify(r.conv.ID)
	if unread {
		r.service.notifyConversationActivity(r.conv)
	}
	r.service.requestRetention(false)
}

// afterSave runs fn once a save confirms the current memory, which includes
// the changes made before this call; a failed save keeps it waiting for the
// housekeeping retry. Across a restart it is lost with the unsaved changes.
func (r *runner) afterSave(fn func()) { r.saved = append(r.saved, fn) }

// batch makes fn one transition: its state changes and events are stored
// by one save, and the process actions it leads to (effect, afterSave) run
// only after that save. Inside a batch or an output chunk it just runs fn.
func (r *runner) batch(fn func()) {
	if r.applying {
		fn()
		return
	}
	emitted := r.conv.EventSeq
	r.applying = true
	fn()
	r.applying = false
	if r.conv.EventSeq != emitted || r.dirty || len(r.saved) > 0 {
		r.save()
	}
}

// runSaved runs the waiting actions in order. An action may save again; a
// failed nested save leaves the rest for the next confirmed one.
func (r *runner) runSaved() {
	for len(r.saved) > 0 && !r.dirty && !r.applying && !r.fenced {
		next := r.saved[0]
		r.saved = r.saved[1:]
		next()
	}
}

// effect runs fn, an action outside the stored state (process input, a
// process start or cancel), once the state it follows from is stored.
// Output is applied a chunk at a time with one save: an action of the chunk
// waits for that save, so a chunk whose save failed sends nothing and starts
// or ends nothing. It is dropped when role's process changed, began to end
// (an Ending was saved meanwhile) or ended, or the conversation began to
// stop.
// Cancellations an Ending needs do not go through here (cancelEnding).
func (r *runner) effect(role Role, fn func()) {
	if r.fenced {
		return
	}
	if !r.applying {
		fn()
		return
	}
	generation := r.conv.Participant(role).Generation
	r.afterSave(func() {
		a := r.conv.Participant(role)
		// An effect still waiting for a save never reaches a process that
		// is ending or whose end was applied.
		if a != nil && a.Generation == generation && a.Ending == nil && !a.ProcessEnded && !r.closing() && !r.fenced {
			fn()
		}
	})
}

func (r *runner) setAgentState(role Role, state AgentState, reason string) {
	r.changeAgentState(role, state, reason, nil)
}

// changeAgentState is setAgentState with more data for its agent.status (a
// failed Codex start: phase, execution_id). With data the event is
// published also when state and reason stay (the next failure of a retry).
// A phase in data is kept with the reason (StatePhase) until the reason
// changes. Changes into restarting or unavailable are logged once saved.
func (r *runner) changeAgentState(role Role, state AgentState, reason string, data map[string]any) {
	a := r.conv.Participant(role)
	if a.State == state && a.StateReason == reason && data == nil {
		return
	}
	previous := a.State
	if phase, ok := data["phase"].(string); ok {
		a.StatePhase = phase
	} else if a.StateReason != reason {
		a.StatePhase = ""
	}
	a.State, a.StateReason = state, reason
	if a.Wait != nil && state != AgentStarting && state != AgentRestarting {
		r.waitEnded(role, state) // only a start waits; this agent.status ends it
	}
	if state == AgentIdle || state == AgentUnavailable || state == AgentStopped {
		// Retired before the event, so the save that records the new state
		// also removes them from storage.
		r.forgetNotices(role)
	}
	event := map[string]any{"state": string(state), "reason": reason, "generation": a.Generation}
	maps.Copy(event, data)
	if a.Wait != nil {
		event["waiting"] = a.Wait.event() // the wait goes on
	}
	id, _ := event["execution_id"].(string)
	recorded := r.recordExecutionEvent(EventAgentStatus, role, id, event)
	if state == AgentRestarting || state == AgentUnavailable {
		r.logState(recorded, a.StatePhase)
	}
	unavailable := state == AgentUnavailable && previous != AgentUnavailable
	if unavailable {
		r.owePartnerUnavailable(role, reason)
	}
	// One save stores the state, its retired notices and the partner's new one.
	r.save()
	if unavailable {
		r.partnerUnavailable(role)
	}
}

func (r *runner) setStatus(status Status, reason string) {
	r.conv.Status, r.conv.StatusReason = status, reason
	if status.Terminal() {
		now := r.now()
		r.conv.StoppedAt = &now
		// Its message keys and outcomes are kept until the history limit
		// removes its whole message set (it is settled by then).
		r.settleInbox()
		r.closeRoomQuestions()
		r.settleAllOperations()
		r.afterSave(r.archive)
	}
	r.emit(EventConversationStatus, "", map[string]any{"status": string(status), "reason": reason})
}

func (r *runner) touch() { r.conv.ActivityAt = r.now() }

// logState writes role's state to the V1 log (Graylog) once the save that
// holds it is confirmed: the conversation's events are only in the store.
// IDs, names and reasons only, never message text.
func (r *runner) logState(event Event, phase string) {
	state, _ := event.Data["state"].(string)
	message := "conversation participant " + state
	fields := []any{"conversation_id", event.ConversationID, "role", string(event.Role), "kind", event.Agent,
		"state", state, "reason", event.Data["reason"], "phase", phase, "generation", event.Generation}
	if event.ExecutionID != "" {
		fields = append(fields, "execution_id", event.ExecutionID)
	}
	for _, key := range []string{"code", "exit_code"} {
		if value, ok := event.Data[key]; ok {
			fields = append(fields, key, value)
		}
	}
	r.afterSave(func() { r.service.logger.Warn(message, fields...) })
}
