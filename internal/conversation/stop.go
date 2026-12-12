package conversation

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

// requestStop saves a stop intent, then ends both processes. It fails only
// when the intent could not be saved. Unconfirmed cancellations are retried
// by housekeeping and, after a Manager restart, by recover.
func (r *runner) requestStop(status Status, reason string) error {
	if err := r.saveStopIntent(status, reason); err != nil {
		return err
	}
	r.continueStop()
	return nil
}

func (r *runner) saveStopIntent(status Status, reason string) error {
	if r.conv.Status.Terminal() {
		return nil
	}
	if r.conv.StopStatus == "" {
		r.conv.StopStatus, r.conv.StopReason = status, reason
		r.dirty = true
	}
	if r.dirty {
		return r.save()
	}
	return nil
}

// continueStop cancels what is still running and, once both cancellations
// are confirmed, commits the terminal status of the saved stop intent.
func (r *runner) continueStop() {
	if r.conv.StopStatus == "" || r.conv.Status.Terminal() || r.dirty || r.fenced {
		return // nothing to stop, or the intent is not saved yet
	}
	ended := true
	for _, role := range r.conv.Roles() {
		if !r.endAgent(role, AgentStopped, r.conv.StopReason) {
			ended = false
		}
	}
	// Executions of earlier attempts are the pair's to stop too.
	if !r.settleOwnership() {
		ended = false
	}
	reason := r.conv.StopReason
	if ended && reason == ReasonSandboxClosed {
		reason, ended = r.sandboxDeletionStopReason()
	}
	if ended {
		if turn := r.conv.ControlledTurn; turn != nil && !turn.Drained {
			if !turn.finished() {
				turn.State, turn.Reason = "interrupted", reason
			}
			turn.Drained = true
			r.dirty = true
		}
		r.setStatus(r.conv.StopStatus, reason)
	}
}

func (r *runner) sandboxDeletionStopReason() (string, bool) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	sandbox, err := r.service.sandboxes.Get(ctx, r.conv.OwnerID, r.conv.SessionID)
	switch {
	case errors.Is(err, session.ErrNotFound):
		return ReasonSandboxClosed, true
	case err != nil:
		return "", false
	case sandbox.Status == session.StateDeleted:
		return ReasonSandboxClosed, true
	}
	lifecycle := sandbox.Lifecycle
	if lifecycle.PendingDelete != nil {
		return "", false
	}
	// Failed deletions can retain a cursor for a later retry. The result
	// for that operation still lets the conversation settle now.
	if deleting, result := lifecycle.Delete, lifecycle.LastDeleteResult; deleting != nil &&
		(result == nil || result.OperationID != deleting.OperationID) {
		return "", false
	}
	return ReasonSandboxDeleteIncomplete, true
}

func (r *runner) housekeeping() {
	if r.fenced {
		return
	}
	if (r.unpersisted() || r.linksPending()) && r.save() != nil {
		return
	}
	r.archive()
	r.recordConfiguration()
	// A saved Ending whose cancellation was not accepted yet is retried.
	for _, role := range r.conv.Roles() {
		r.cancelEnding(role)
	}
	if r.conv.StopStatus != "" {
		r.continueStop()
		return
	}
	r.settleOwnership()
	r.controlledTick()
	if r.closing() || r.conv.Status != StatusActive {
		return
	}
	r.observeSandboxRecovery()
	r.retryMessengerStart()
	// Messages normally leave on a receipt or a timer; this is the fallback.
	r.wakeOwed()
	for _, role := range r.conv.Roles() {
		r.resolveSending(role)
		r.inspectTerminals(role)
		r.retireStalled(role)
		r.checkAcceptance(role)
		r.retryWait(role)
		r.pump(role)
		// Notices whose input was refused are retried by the same process.
		r.sendNotices(role)
	}
	if !r.conv.ServiceControlled {
		r.idleCheck()
	}
}

// afterTerminalInspection reruns idle and retirement checks when the Codex
// background-terminal inspection settles at the end of a runner command.
func (r *runner) afterTerminalInspection() {
	if !r.inspected {
		return
	}
	r.inspected = false
	if r.conv.ServiceControlled || r.fenced || r.applying || r.conv.Status != StatusActive || r.conv.StopStatus != "" || r.unconfirmedMemory() {
		return
	}
	for _, role := range r.conv.Roles() {
		r.retireStalled(role)
	}
	for _, role := range r.conv.Roles() {
		r.inspectTerminals(role)
	}
	r.idleCheck()
}

// idleCheck ends the process of every quiet participant once the
// conversation had no activity for idle_seconds.
func (r *runner) idleCheck() {
	if r.service.now().Sub(r.conv.ActivityAt) < idleTimeout {
		return
	}
	// A running turn is activity even when a long tool prints nothing, and
	// so is work that outlives a turn or owes one.
	for _, role := range r.conv.Roles() {
		switch a := r.conv.Participant(role); a.State {
		case AgentWorking:
			return
		case AgentStarting, AgentRestarting:
			// A start that waits for the sandbox is no activity of its
			// partner: a quiet partner still ends, and frees
			// what it holds.
			if a.Wait == nil {
				return
			}
		case AgentReady:
			if r.backgroundWork(role) {
				return
			}
		}
	}
	for _, role := range r.conv.Roles() {
		// The idle stop is published once the process has ended
		// (finishEnding); until then the agent stays ready, and a failed
		// cancellation is retried on the next tick.
		if r.quiet(role) && !r.unconfirmedInput(role) {
			r.endAgent(role, AgentIdle, "inactivity")
		}
	}
}

// claudeWakeupWait bounds the turn a Claude process owes once one of its
// background tasks ended: the CLI starts that turn on its own (probe: about
// 100 ms after its task list empties), and until then the process is not
// idle.
const claudeWakeupWait = time.Minute

// quiet reports whether role's process may be ended for running nothing:
// the idle stop and the retirement of a stalled write share it. The participant is ready (no turn) and not ending, this Manager read
// the process's missed output and no output waits for the outbox (either
// may show the process busy), and it runs no background work.
func (r *runner) quiet(role Role) bool {
	return r.quietBesideTerminals(role) && !r.backgroundWork(role)
}

// quietBesideTerminals is quiet but for the background terminals of a
// Codex process, which only the CLI's list settles (inspectTerminals).
func (r *runner) quietBesideTerminals(role Role) bool {
	a, live := r.conv.Participant(role), r.live[role.index()]
	return live != nil && live.caughtUp && !r.backlogged.Load() && r.heldOutput.Load() == 0 && a.State == AgentReady && a.Ending == nil && !a.ProcessEnded &&
		!r.taskWork(role) && !r.noticesUnsettled(role) && !r.operationsOpen(role)
}

// backgroundWork reports work of role's process outside a turn (taskWork),
// or a Codex command that may have outlived its turn (terminals.go).
func (r *runner) backgroundWork(role Role) bool {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if r.taskWork(role) {
		return true
	}
	return a.Spec.Kind == agents.Codex && (live == nil || r.codexTerminalsBusy(role, live))
}

// taskWork reports a turn that takes no input (a Codex compaction), a
// Codex turn the provider confirmed whose start V1 did not see, a
// background task or one V1 cannot rule out (backgroundUnknown), or the
// turn a Claude process owes for a background task that ended. A Claude
// tool ends within its turn; Claude work that outlives one is a background
// task.
func (r *runner) taskWork(role Role) bool {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if len(a.Background) > 0 || a.backgroundUnknown() || a.turnUnknown() || (live != nil && live.inputBlocked != "") || a.answeredTurn() {
		return true
	}
	return a.Spec.Kind == agents.Claude && a.WakeupAt != nil && r.service.now().Sub(*a.WakeupAt) < claudeWakeupWait
}

// inputStallLimit bounds how long a sending message waits for a receipt
// while its participant runs nothing else.
const inputStallLimit = 2 * time.Minute

// retireStalled ends role's process once its sending message got no
// receipt for inputStallLimit after its write, or another input to the
// same process (a notice), was last handed over, while the participant was
// quiet and the provider did not report the message received (Claude
// queued it). Then V1 cannot learn whether it was
// written: a runtime agent from before sequenced input, a write that
// cannot be rebuilt as it was, or a write the provider never confirmed.
// The wait is saved with the message (StalledSince) and counted only once
// this Manager read the process's missed output, which may hold a receipt
// or show the process busy; it counts known quiet time only: whatever is
// not known quiet (a Codex process whose background terminals are not
// known, work seen or output lost) starts it anew. The message gets its
// outcome with the process's end (unknown, never written again); the
// participant goes idle, and its next message resumes the conversation.
func (r *runner) retireStalled(role Role) {
	live, entry := r.live[role.index()], r.sending(role)
	if live == nil || entry == nil || !live.caughtUp {
		return // its missed output is not read yet: neither counted nor reset
	}
	if !r.quiet(role) || entry.ReceivedAt != nil {
		r.stallEnds(entry)
		return
	}
	if entry.StalledSince == nil {
		now := r.now()
		entry.StalledSince, r.dirty = &now, true
		return
	}
	if r.service.now().Sub(*entry.StalledSince) < inputStallLimit {
		return
	}
	r.service.logger.Warn("conversation message got no receipt; ending its process", "conversation_id", r.conv.ID, "role", role, "message_id", entry.ID)
	r.endAgent(role, AgentIdle, "input_unconfirmed")
}

// stallEnds clears the wait of a sending message for its receipt: its
// write was handed over, or its process showed it is busy or may be.
func (r *runner) stallEnds(entry *InboxEntry) {
	if entry != nil && entry.StalledSince != nil {
		entry.StalledSince, r.dirty = nil, true
	}
}

// unconfirmedInput reports input to role that its process has not
// confirmed yet, or that waits to be written: the participant is busy, not
// idle.
func (r *runner) unconfirmedInput(role Role) bool {
	return slices.ContainsFunc(r.conv.Inbox, func(e InboxEntry) bool { return e.To == role })
}
