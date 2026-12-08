package conversation

import (
	"context"
)

// reasonRecoveryRequired fails what a participant is owed and makes it
// unavailable when automatic recovery of its sandbox stopped. Why it stopped
// is the sandbox's recovery, not this reason.
const reasonRecoveryRequired = "sandbox_recovery_required"

// reasonSandboxRecovered: a participant made unavailable by that verdict is
// idle again once the sandbox is read as no longer required.
const reasonSandboxRecovered = "sandbox_recovered"

// sandboxRecoveryRequired ends a start the sandbox will not take.
func (r *runner) sandboxRecoveryRequired(role Role, err error) {
	r.service.logger.Warn("pair agent cannot start: sandbox recovery required", "pair_id", r.conv.ID, "role", role, "category", "definite", "error", err)
	r.recoveryRequired = [2]bool{true, true}
	r.applyRecoveryRequired(role)
}

// applyRecoveryRequired gives role's messages known not to have been
// written their outcome: the sandbox will not take a start, so none would
// be written. A message that may have been written keeps its own outcome.
//
// The verdict proves no process ended: what the participant owns stays
// its own, in its state, until its end is read as usual (holdsProcess). A
// start the sandbox refused stored nothing: its intent ends here, as with a
// stop, so no later Manager replays it. A participant that owns nothing
// becomes unavailable; one that still does becomes so only if its next
// start is refused the same way; one unavailable already keeps its reason.
func (r *runner) applyRecoveryRequired(role Role) {
	a, i := r.conv.Participant(role), role.index()
	r.failAccepted(role, reasonRecoveryRequired)
	if live := r.live[i]; live != nil {
		live.startOwed = nil
	}
	if r.refused[i] && !r.halfStarts[i] && len(a.StartArgv) > 0 {
		a.StartArgv, r.refused[i] = nil, false
		r.dirty = true
	}
	if r.holdsProcess(role) || a.State == AgentStopped || a.State == AgentUnavailable {
		// Owned, stopped, or unavailable already: one that is unavailable
		// for its own reason (a spent restart budget, a failed start) keeps
		// that reason, and the sandbox's recovery never releases it.
		return
	}
	r.setAgentState(role, AgentUnavailable, reasonRecoveryRequired)
}

// holdsProcess: role owns an execution whose end was not read yet (also
// one whose start awaits the runtime's confirmation, or that is being
// ended), or a start intent that may have created one.
func (r *runner) holdsProcess(role Role) bool {
	a := r.conv.Participant(role)
	return r.hasProcess(role) || a.Ending != nil || r.halfStarts[role.index()] || len(a.StartArgv) > 0
}

// storedRecoveryRequired: a participant's stored state carries the verdict
// (it survives a Manager restart; the runner's own flag does not).
func (r *runner) storedRecoveryRequired() bool {
	for _, role := range r.conv.Roles() {
		if a := r.conv.Participant(role); a.State == AgentUnavailable && a.StateReason == reasonRecoveryRequired {
			return true
		}
	}
	return false
}

// sandboxRecovery reads whether automatic recovery of the sandbox stopped.
// known is false when the sandbox could not be read: that is neither a
// verdict nor a sign that it works.
func (r *runner) sandboxRecovery() (required, known bool) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	sandbox, err := r.service.sandboxes.Get(ctx, r.conv.OwnerID, r.conv.SessionID)
	if err != nil {
		if !r.recoveryUnread {
			r.service.logger.Warn("conversation cannot read its sandbox's recovery; no verdict applied", "conversation_id", r.conv.ID, "session_id", r.conv.SessionID, "error", err)
		}
		r.recoveryUnread = true
		return false, false
	}
	r.recoveryUnread = false
	return sandbox.RecoveryRequired(), true
}

// observeSandboxRecovery follows the sandbox's recovery (housekeeping): once
// it stopped, what waits behind a process that cannot end or a start that
// cannot run gets its outcome without a new message. The sandbox is read
// only while messages wait; whether a verdict still holds is read again by
// the admission of a new message.
func (r *runner) observeSandboxRecovery() {
	if r.fenced || r.closing() || r.conv.Status != StatusActive || r.conv.StopStatus != "" {
		return
	}
	if !r.messagesWait() {
		return
	}
	required, known := r.sandboxRecovery()
	if !known {
		return
	}
	if !required {
		r.sandboxRecovered()
	} else {
		r.recoveryRequired = [2]bool{true, true}
		for _, role := range r.conv.Roles() {
			r.applyRecoveryRequired(role)
		}
	}
	if r.dirty {
		r.save()
	}
}

// sandboxRecovered applies a read that the sandbox's recovery is no longer
// required: the verdict is forgotten, and a participant whose state still
// carries it and that owns nothing is idle again, so the ordinary path
// starts it (a message to it, also its partner's) and admission stops
// reading the sandbox.
func (r *runner) sandboxRecovered() {
	r.recoveryRequired = [2]bool{}
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		if a.State == AgentUnavailable && a.StateReason == reasonRecoveryRequired && !r.holdsProcess(role) {
			r.setAgentState(role, AgentIdle, reasonSandboxRecovered)
		}
	}
}

// messagesWait: a participant has accepted messages it cannot take now (a
// process ending or retired, a start that waits or is unresolved).
func (r *runner) messagesWait() bool {
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		blocked := a.Ending != nil || len(a.Retiring) > 0 || r.halfStarts[role.index()] || a.Wait != nil || a.State == AgentUnavailable
		if blocked && r.hasAccepted(role) {
			return true
		}
	}
	return false
}

// admissionRecoveryRequired: a new message to role gets its outcome at
// once. A verdict this runner learned or a participant's stored state
// carries is read again from the sandbox, so a sandbox that recovered
// meanwhile takes the message the ordinary way; an unreadable sandbox
// decides nothing and the message is accepted.
func (r *runner) admissionRecoveryRequired(role Role) bool {
	if !r.recoveryRequired[role.index()] && !r.storedRecoveryRequired() {
		return false
	}
	required, known := r.sandboxRecovery()
	if !known {
		return false
	}
	if !required {
		r.sandboxRecovered()
		return false
	}
	r.recoveryRequired = [2]bool{true, true}
	return true
}
