package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// Why a participant's start waits.
const (
	waitSandbox    = "sandbox_not_ready" // the sandbox cannot take work now
	waitCapacity   = "capacity"          // no execution slot or no space for the output is free now
	waitUnresolved = "start_unresolved"  // whether the last Create was accepted is not known yet
)

// startWaits reports a Create refusal after which the same start is
// repeated: the sandbox or the execution service cannot take it now, and
// nothing was stored. A sandbox being deleted never will (startFailed).
func startWaits(err error) bool {
	return errors.Is(err, execution.ErrOutputNotAdmitted) || errors.Is(err, execution.ErrCapacity) && !errors.Is(err, execution.ErrSandboxDeleting)
}

func waitCause(err error) string {
	if errors.Is(err, execution.ErrSandboxNotReady) {
		return waitSandbox
	}
	return waitCapacity
}

// waitForStart makes role's start wait: what it is owed stays
// accepted, its state, reason and phase stay what they are (a failed Codex
// start's retry keeps why it restarts), and one agent.status with waiting
// says so. A repeat of the same wait publishes nothing; a new cause is
// published with the time the wait began.
func (r *runner) waitForStart(role Role, cause string, err error) {
	a := r.conv.Participant(role)
	if a.Wait != nil && a.Wait.Cause == cause {
		return
	}
	since := r.now()
	if a.Wait != nil {
		since = a.Wait.Since
	}
	a.Wait = &StartWait{Cause: cause, Since: since}
	r.dirty = true
	r.record(EventAgentStatus, role, r.waitStatus(a, a.Wait.event()))
	category := "temporary"
	if cause == waitUnresolved {
		category = "unknown"
	}
	fields := []any{"conversation_id", r.conv.ID, "role", string(role), "kind", a.Spec.Kind, "state", string(a.State), "reason", a.StateReason,
		"phase", a.StatePhase, "generation", a.Generation, "cause", cause, "category", category, "error", err}
	r.afterSave(func() { r.service.logger.Warn("conversation participant waits to start", fields...) })
	r.save()
}

// endWait ends role's wait while its start goes on: the execution was
// created, or one of unknown outcome was found. Published with the state
// unchanged and waiting null. (A new state other than starting or
// restarting ends a wait too: changeAgentState.)
func (r *runner) endWait(role Role) {
	a := r.conv.Participant(role)
	if a.Wait == nil {
		return
	}
	r.waitEnded(role, a.State)
	r.record(EventAgentStatus, role, r.waitStatus(a, nil))
}

// waitEnded clears role's wait and logs how long it lasted and how it
// ended, once the save that holds it is confirmed.
func (r *runner) waitEnded(role Role, state AgentState) {
	a := r.conv.Participant(role)
	r.regenerate[role.index()], r.retryDelay[role.index()] = false, 0
	fields := []any{"conversation_id", r.conv.ID, "role", string(role), "kind", a.Spec.Kind, "state", string(state), "cause", a.Wait.Cause,
		"generation", a.Generation, "waited_seconds", int(r.now().Sub(a.Wait.Since).Seconds())}
	a.Wait = nil
	r.dirty = true
	r.afterSave(func() { r.service.logger.Info("conversation participant wait ended", fields...) })
}

// event is the waiting value of an agent.status.
func (w StartWait) event() map[string]any {
	return map[string]any{"cause": w.Cause, "since": w.Since.UTC().Format(time.RFC3339Nano)}
}

// waitStatus is the agent.status of a wait's start or end (waiting nil):
// the participant's current state, reason and phase.
func (r *runner) waitStatus(a *Participant, waiting map[string]any) map[string]any {
	data := map[string]any{"state": string(a.State), "reason": a.StateReason, "generation": a.Generation, "waiting": nil}
	if waiting != nil {
		data["waiting"] = waiting
	}
	if a.StatePhase != "" {
		data["phase"] = a.StatePhase
	}
	return data
}

// retryWait repeats a start the sandbox refused: the same
// stored start under the same key, with no restart counted. A start of
// unknown outcome is not repeated here: finishHalfStart resolves it.
func (r *runner) retryWait(role Role) {
	a, live, i := r.conv.Participant(role), r.live[role.index()], role.index()
	if r.regenerate[i] {
		if r.halfStarts[i] || a.Wait == nil || a.Ending != nil || r.closing() || (a.State != AgentStarting && a.State != AgentRestarting) || r.now().Before(r.retryAt[i]) {
			return
		}
		// A new generation: a new key by the formula every release
		// replays; state, reason and phase stay, and no restart is
		// counted. In a batch its Create waits for the save of its intent:
		// a failed save is retried, it fails no start.
		r.batch(func() { r.startAgent(role, true, a.State, a.StateReason) })
		return
	}
	if !r.refused[i] || r.halfStarts[i] || a.Wait == nil || live == nil || live.generation != a.Generation {
		return
	}
	r.launch(role, a.Generation)
}

// capacityRetryMax bounds the delay between the generations of a start the
// runtime keeps refusing for want of room: each leaves one failed execution.
const capacityRetryMax = time.Minute

// capacityRefused handles a start whose execution id the runtime rejected
// before acceptance because its execution or process-owner capacity was
// full: no process ran, so nothing is counted as a restart,
// and what the participant is owed waits. The rejected execution stays
// owned until it is confirmed gone; the next attempt is a new generation
// (retryWait), after a delay that doubles up to capacityRetryMax.
func (r *runner) capacityRefused(role Role, id, failure string) {
	a, i := r.conv.Participant(role), role.index()
	a.StartArgv = nil
	if a.ExecutionID == id {
		a.ExecutionID = ""
	}
	r.retire(role, id)
	r.dirty = true
	delay := max(r.retryDelay[i], housekeepingPeriod)
	r.retryAt[i], r.retryDelay[i] = r.now().Add(delay), min(2*delay, capacityRetryMax)
	r.regenerate[i] = true
	r.waitForStart(role, waitCapacity, fmt.Errorf("runtime rejected execution %s for capacity: %s", id, failure))
	if r.dirty {
		r.save() // the intent is gone before anything else starts
	}
}

// runs reports an execution whose start the runtime confirmed and that
// has not ended or been asked to: only then is anything written to it.
func runs(state execution.State) bool { return state == execution.StateRunning }

// awaitAcceptance owns execution id of the current start, which V1 stored
// but whose start the runtime has not confirmed (its dispatch answer was
// lost, or a replay found it not dispatched yet): the start waits, nothing
// is written to it and a Codex handshake does not begin until it runs
// (checkAcceptance). A rejection for capacity that ends it is a wait like
// any (processEnded), never a restart.
func (r *runner) awaitAcceptance(role Role, live *liveAgent, id string) {
	a := r.conv.Participant(role)
	a.ExecutionID, a.StartArgv = id, nil
	live.accepting = true
	r.dirty = true
	r.waitForStart(role, waitUnresolved, fmt.Errorf("execution %s is not confirmed by the runtime yet", id))
	if r.dirty {
		r.save()
	}
	r.attach(role, live, id, 0)
	r.checkAcceptance(role)
}

// checkAcceptance begins the process awaitAcceptance holds once its
// execution runs. A confirmed end before dispatch has no output to drain.
func (r *runner) checkAcceptance(role Role) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if live == nil || !live.accepting || live.generation != a.Generation || a.ExecutionID == "" || a.Ending != nil || r.closing() {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	record, err := r.service.executions.Lookup(ctx, r.conv.OwnerID, a.ExecutionID)
	cancel()
	if err != nil || record.ID != a.ExecutionID {
		return
	}
	if confirmedNonStart(record.Status, record.Reason, record.StartedAt) != "" {
		r.processEnded(role, a.Generation, terminalRecordState(record))
		return
	}
	if !runs(record.Status) {
		return // the end of a process that ran comes through the stream
	}
	live.accepting = false
	r.endWait(role)
	r.recordStart(role, a.ExecutionID)
	r.save()
	r.begin(role)
}

// othersBusy reports whether a participant other than role works, starts,
// waits to start or runs background work: the conversation is not idle
// then.
func (r *runner) othersBusy(role Role) bool {
	for _, other := range r.conv.Roles() {
		a := r.conv.Participant(other)
		if other == role {
			continue
		}
		if a.Wait != nil || a.State == AgentWorking || a.State == AgentStarting || a.State == AgentRestarting || (a.State == AgentReady && r.backgroundWork(other)) {
			return true
		}
	}
	return false
}
