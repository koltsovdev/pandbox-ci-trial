package conversation

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// runningTurn is the turn role's provider runs as V1 knows it: the observed
// open turn, or a Codex turn the provider confirmed whose start V1 did not
// see (answeredTurn). known is false while this Manager has not read the
// process's backlog (a turn may run that V1 has not seen yet), while the
// provider named another turn than the observed open one (PendingTurn),
// and while lost output of a Codex process may hide a running turn with
// none known (turnUnknown).
func (r *runner) runningTurn(role Role) (turn string, known bool) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	following := live != nil && live.generation == a.Generation && live.caughtUp
	return a.runningTurn(r.halfStarts[role.index()], following)
}

// runningTurn is the stored part of the runner's runningTurn: halfStart is
// a start V1 did not finish, following that V1 follows the current process
// and has read its journal to the end.
func (a *Participant) runningTurn(halfStart, following bool) (turn string, known bool) {
	if a.Generation == 0 || a.ProcessEnded || (!a.running() && a.Ending == nil && !halfStart) {
		return "", true // no process: never started, its end applied, or none owned
	}
	if !following || a.PendingTurn != "" {
		return "", false // a process V1 does not follow (yet), or does not know the turn of
	}
	if a.turnUnknown() && a.TurnID == "" {
		return "", false // a turn a gap hid may run
	}
	if a.State == AgentWorking || a.answeredTurn() {
		return a.TurnID, true
	}
	return "", true
}

// cancelNamed reports that an interrupt can name the running turn: a
// Claude turn only by a message V1 has of it (claudeNames).
func (a *Participant) cancelNamed() bool {
	return a.Spec.Kind != agents.Claude || len(a.claudeNames()) != 0
}

// CancelableTurn is the candidate expected_turn_id of a cancel of role,
// read from the stored state by the rules a cancel is admitted with
// (operationAdmissible, cancelAdmissible): false when the stored state
// refuses a cancel or leaves nothing to stop. The stored state is not all
// of the admission: the runner also refuses while it does not follow the
// process to the end of its journal (ErrTurnUnknown, for instance just
// after a restart) and while its outbox is backlogged (ErrBacklog). An
// admitted cancel is not its execution either: its interrupt may still
// wait (cancelEligible) for a process that is ending or a Codex turn start
// in flight. A cancel's own checks decide; this only informs. A turn ID
// with surrounding spaces is never named: the API trims expected_turn_id,
// and an empty one means any turn.
func (c Conversation) CancelableTurn(role Role) (string, bool) {
	a := c.Participant(role)
	if a == nil || c.ServiceControlled || c.closing() || a.State == AgentStopped || c.Status != StatusActive ||
		c.finishedCount() >= finishedAdmission || c.openCancel(role) {
		return "", false
	}
	turn, known := a.runningTurn(false, true)
	if !known || turn == "" || turn != strings.TrimSpace(turn) || !a.cancelNamed() {
		return "", false
	}
	return turn, true
}

// cancelAdmissible checks a cancel against the running turn: expected_turn_id
// must name it. A running Claude turn is refused only when V1 has no
// message that names it (claudeNames): the interrupt would then stop
// whatever turn runs when the CLI reads it, a later message's too.
func (r *runner) cancelAdmissible(role Role, expected string) error {
	turn, known := r.runningTurn(role)
	if !known {
		return ErrTurnUnknown // needs evidence that determines the running turn
	}
	if expected != "" && expected != turn {
		return ErrTurnChanged
	}
	if turn == "" {
		return nil // noop
	}
	if !r.conv.Participant(role).cancelNamed() {
		return ErrTurnNotCancelable
	}
	return nil
}

// interruptAdmissible checks a message with delivery interrupt: the cancel
// it opens must be possible (cancelAdmissible), unless a cancel of role is
// open already, which the message waits behind.
func (r *runner) interruptAdmissible(role Role, delivery string) error {
	if delivery != DeliveryInterrupt || r.openCancel(role) {
		return nil
	}
	return r.cancelAdmissible(role, "")
}

// openCancel reports a cancel of role that is not settled.
func (r *runner) openCancel(role Role) bool { return r.conv.openCancel(role) }

func (c *Conversation) openCancel(role Role) bool {
	return slices.ContainsFunc(c.Operations, func(o Operation) bool { return o.Role == role && o.Kind == OperationCancel })
}

// openInterruptCancel opens the cancel an interrupt message makes, in the
// save that accepts the message: of the turn running then. With a cancel
// open already the message joins that one; with no turn running there is
// nothing to cancel, and the message goes as it is. It returns the cancel
// the message waits behind (nil: none), whose target it waits out.
func (r *runner) openInterruptCancel(role Role, messageID string) *Operation {
	for index := range r.conv.Operations {
		if o := &r.conv.Operations[index]; o.Role == role && o.Kind == OperationCancel {
			return o
		}
	}
	o := Operation{ConversationID: r.conv.ID, ID: newMessageID(), Kind: OperationCancel, Role: role, State: OperationRequested, RequestedAt: r.now(), MessageID: messageID}
	r.bindCancel(&o)
	if o.Finished() {
		return nil
	}
	r.conv.Operations = append(r.conv.Operations, o)
	r.record(EventOperationState, role, operationEventData(o))
	r.afterSave(func() { r.dispatchOperations(role) })
	return &r.conv.Operations[len(r.conv.Operations)-1]
}

// turnWaitedOut reports that an interrupt message may go: the turn it
// interrupts no longer runs (it ended, or its process did). While V1 does
// not know which turn runs, it waits.
func (r *runner) turnWaitedOut(entry *InboxEntry) bool {
	if entry.AfterTurn == "" {
		return true
	}
	a := r.conv.Participant(entry.To)
	if a.Generation != entry.AfterGeneration || a.ProcessEnded {
		return true
	}
	turn, known := r.runningTurn(entry.To)
	return known && turn != entry.AfterTurn
}

// bindCancel gives an accepted cancel its target: the turn running at its
// acceptance, in the process it runs in; with none it is a noop at once.
func (r *runner) bindCancel(o *Operation) {
	turn, _ := r.runningTurn(o.Role)
	if turn == "" {
		now, reason := r.now(), "no_turn"
		o.State, o.StateReason, o.CompletedAt = OperationNoop, &reason, &now
		return
	}
	o.TargetTurnID, o.Generation = &turn, r.conv.Participant(o.Role).Generation
}

// cancelEligible reports that a cancel's interrupt (Codex turn/interrupt,
// Claude interrupt) may be written now: its process is the current one and
// read to its end, and its target is still the running turn. waits: not
// now, but it may become eligible (the backlog is read, a Codex turn/start
// in flight is answered) or the end of its process settles it
// (settleOperations); otherwise its target is over.
func (r *runner) cancelEligible(o Operation) (eligible, waits bool) {
	a, live := r.conv.Participant(o.Role), r.live[o.Role.index()]
	if a.Generation != o.Generation || a.ProcessEnded || a.Ending != nil || live == nil || live.generation != o.Generation {
		return false, true
	}
	turn, known := r.runningTurn(o.Role)
	switch {
	case a.PendingTurn != "" && (o.TargetTurnID == nil || a.PendingTurn != *o.TargetTurnID):
		// The provider named another turn active: the target is over. The
		// cancel is never bound to that turn.
		return false, false
	case !known:
		return false, true
	case o.TargetTurnID == nil || turn != *o.TargetTurnID:
		return false, false
	case !a.cancelNamed():
		// Never while the target runs (cancelAdmissible): an interrupt that
		// names nothing would stop whatever turn runs, so none is written.
		return false, false
	case r.codexStartInFlight(o.Role):
		// turn/interrupt checks the turn it names, but right after an
		// interrupted turn it stopped the next one (probe interrupt): no
		// turn/start of V1's is in flight beside it.
		return false, true
	}
	return true, false
}

// codexStartInFlight reports a turn/start of role's process whose answer
// was not read: a message's, or a notice's by its saved request (also after
// a write whose outcome is not known, or a Manager restart) or by its
// request in memory.
func (r *runner) codexStartInFlight(role Role) bool {
	if entry := r.sending(role); entry != nil && entry.Send != nil && entry.Send.Method == "turn/start" {
		return true
	}
	a := r.conv.Participant(role)
	for _, open := range a.Notices {
		if open.SentTo == a.Generation && open.SentMethod == "turn/start" {
			return true
		}
	}
	if live := r.live[role.index()]; live != nil {
		for _, pending := range live.rpc {
			if pending.purpose == "start" {
				return true
			}
		}
	}
	return false
}

// dispatchCancel writes a requested cancel's interrupt once it is eligible:
// the request is reserved and the cancel marked sent by one save before the
// write, which checks eligibility again. A cancel whose target is gone
// before its write settles without it.
func (r *runner) dispatchCancel(id string) {
	if r.applying {
		r.afterSave(func() { r.dispatchCancel(id) })
		return
	}
	o := r.operation(id)
	if o == nil || o.State != OperationRequested || r.fenced || r.closing() {
		return
	}
	eligible, waits := r.cancelEligible(*o)
	if !eligible {
		if !waits {
			r.batch(func() { r.setOperationState(id, OperationNoop, "target_ended") })
		}
		return
	}
	role := o.Role
	a, live := r.conv.Participant(role), r.live[role.index()]
	request := &OperationRequest{Generation: a.Generation, ExecutionID: a.ExecutionID}
	r.batch(func() {
		if a.Spec.Kind == agents.Claude {
			request.RequestID = claudeCancelRequestPrefix + id
		} else {
			a.RPCNext++
			request.RPCID = a.RPCNext
		}
		r.operation(id).Request = request
		r.setOperationState(id, OperationSent, "")
		live.unwrittenOps[id] = true
		r.effect(role, func() { r.writeCancel(role, id) })
	})
}

// writeCancel writes a sent cancel's interrupt, checking eligibility again
// at the write, and only from a confirmed state: its sent save, with the
// request it reserves, is stored before any byte of it is written. One
// that may become eligible, or whose save is not confirmed yet, stays
// unwritten (this Manager writes it later, dispatchOperations from the
// pump and housekeeping; after a crash nothing writes it, and its
// process's end settles it); one whose target is over settles without it.
func (r *runner) writeCancel(role Role, id string) {
	if r.applying {
		r.afterSave(func() { r.writeCancel(role, id) })
		return
	}
	o, live := r.operation(id), r.live[role.index()]
	if o == nil || o.State != OperationSent || live == nil || !live.unwrittenOps[id] || r.fenced || r.closing() || r.unconfirmedMemory() {
		return
	}
	a := r.conv.Participant(role)
	if o.Request.Generation != a.Generation || o.Request.ExecutionID != a.ExecutionID {
		return // its process ended: settleOperations
	}
	if eligible, waits := r.cancelEligible(*o); !eligible {
		if !waits {
			delete(live.unwrittenOps, id)
			r.batch(func() { r.setOperationState(id, OperationNoop, "target_ended") })
		}
		return
	}
	delete(live.unwrittenOps, id)
	var data []byte
	if a.Spec.Kind == agents.Claude {
		data = claudeInterrupt(o.Request.RequestID, a.claudeNames())
	} else {
		data = codexRequest(o.Request.RPCID, "turn/interrupt", map[string]any{"threadId": a.ConversationID, "turnId": *o.TargetTurnID})
	}
	if err := r.write(role, data); err != nil {
		if errors.Is(err, execution.ErrInputNotDelivered) {
			// The runtime wrote none of it: the target runs on, and nothing
			// is held.
			r.batch(func() { r.setOperationState(id, OperationFailed, "input_refused") })
			return
		}
		// It may have reached the process: its answer or the process's
		// end settles it.
		r.service.logger.Warn("conversation cancel write is unconfirmed", "conversation_id", r.conv.ID, "role", role, "operation_id", id, "error", err)
	}
}

// sentOperation is role's sent operation whose request matches the current
// process and match, nil when none does.
func (r *runner) sentOperation(role Role, match func(OperationRequest) bool) *Operation {
	a := r.conv.Participant(role)
	for index := range r.conv.Operations {
		o := &r.conv.Operations[index]
		if o.Role == role && o.State == OperationSent && o.Request != nil && o.Request.Generation == a.Generation &&
			o.Request.ExecutionID == a.ExecutionID && match(*o.Request) {
			return o
		}
	}
	return nil
}

// codexOperationAnswered applies a Codex answer to an operation's request
// (matched by generation, execution and request ID, also after a Manager
// restart). It reports whether the answer was an operation's. A JSON-RPC
// error does not prove that the request had no effect (answerError); a
// result other than an object is unreadable.
func (r *runner) codexOperationAnswered(role Role, id int64, message *rpcMessage) bool {
	o := r.sentOperation(role, func(request OperationRequest) bool { return request.RPCID == id })
	if o == nil {
		return false
	}
	answer := &OperationAnswer{Outcome: answerAccepted, At: r.now()}
	var result map[string]json.RawMessage
	switch {
	case message.Error != nil:
		answer.Outcome, answer.Code, answer.Message = answerError, message.Error.Code, bounded(message.Error.Message, failureTextLimit)
	case json.Unmarshal(message.Result, &result) != nil || result == nil:
		answer.Outcome = answerUnreadable
	}
	r.operationAnswered(o, answer)
	return true
}

// operationAnswered stores an operation's answer, once, with the output
// that carried it, and settles the operation when that is enough.
func (r *runner) operationAnswered(o *Operation, answer *OperationAnswer) {
	if o.Answer != nil {
		return
	}
	o.Answer, r.dirty = answer, true
	if live := r.live[o.Role.index()]; live != nil {
		delete(live.unwrittenOps, o.ID) // its answer proves the write
	}
	r.settleCancel(o.ID, false)
}

// operationTurnEnded records the end of role's turn turnID for the cancels
// that target it in the current process; native: the provider reported it.
func (r *runner) operationTurnEnded(role Role, turnID, status string, native bool) {
	a := r.conv.Participant(role)
	for _, o := range slices.Clone(r.conv.Operations) {
		if o.Role != role || o.Kind != OperationCancel || o.Generation != a.Generation || o.TargetTurnID == nil || *o.TargetTurnID != turnID || o.TargetEnd != nil {
			continue
		}
		r.operation(o.ID).TargetEnd = &OperationTurnEnd{Status: status, Native: native, At: r.now()}
		r.dirty = true
		if o.State == OperationRequested {
			r.batch(func() { r.setOperationState(o.ID, OperationNoop, "target_ended") })
			continue
		}
		r.settleCancel(o.ID, false)
	}
}

// settleCancel gives a sent cancel its outcome once its evidence is enough.
// The input it holds goes only then: every answer, also an error or an
// unreadable one (neither proves that the interrupt did nothing), needs the
// end of its target as well, and with no answer only the end of its
// process proves that the interrupt can no longer be read. processEnded:
// that process ended.
func (r *runner) settleCancel(id string, processEnded bool) {
	o := r.operation(id)
	if o == nil || o.State != OperationSent {
		return
	}
	answer, end := o.Answer, o.TargetEnd
	state, reason := "", ""
	switch {
	case answer == nil:
		if processEnded {
			state, reason = OperationUnknown, "process_ended"
			if live := r.live[o.Role.index()]; live != nil && live.unwrittenOps[id] {
				state = OperationNoop // never written: its target ended with the process
			}
		}
	case answer.Outcome == answerError || answer.Outcome == answerUnreadable:
		if end != nil || processEnded {
			state, reason = OperationUnknown, answer.Outcome+"_answer"
		}
	case end == nil:
		if processEnded {
			state, reason = OperationUnknown, "process_ended"
		}
	case !end.Native:
		state, reason = OperationUnknown, "end_not_observed"
	case answer.Outcome == answerSpared || answer.Outcome == answerIdle:
		// Claude: the interrupt found the target over and stopped nothing.
		state, reason = OperationCompleted, "target_ended"
	default: // accepted or stopped, and the provider reported the target's end
		state = OperationCompleted
	}
	if state == "" {
		return
	}
	if live := r.live[o.Role.index()]; live != nil {
		delete(live.unwrittenOps, id)
	}
	r.batch(func() { r.setOperationState(id, state, reason) })
}
