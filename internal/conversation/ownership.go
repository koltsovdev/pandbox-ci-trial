package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// createTimeout bounds one execution Create (a start or its replay).
const createTimeout = 30 * time.Second

// createExecution submits the saved start intent of the current generation.
// The idempotency key names the generation, so a replay returns the
// execution an earlier attempt got accepted.
func (r *runner) createExecution(role Role) (execution.Record, error) {
	if r.fenced {
		return execution.Record{}, ErrConflict
	}
	a := r.conv.Participant(role)
	ctx, cancel := context.WithTimeout(r.ctx, createTimeout)
	defer cancel()
	peerKey := ""
	if r.startTools(role).channel(r.conv.Paired()) {
		peerKey = a.ProcessKey
	}
	request := execution.CreateRequest{
		Agent:   &execution.AgentAnnotation{Launcher: execution.PairLauncher, Kind: a.Spec.Kind, Model: a.Spec.Model, Effort: a.Spec.Effort},
		OwnerID: r.conv.OwnerID, SessionID: r.conv.SessionID,
		IdempotencyKey: r.startKey(role),
		Argv:           a.StartArgv, LiveInput: true, PeerKey: peerKey,
	}
	if r.conv.ServiceControlled {
		turn := r.conv.ControlledTurn
		if turn == nil {
			return execution.Record{}, execution.ErrInvalidInput
		}
		request.WorkingDir, request.DeadlineAt, request.ExpectedIncarnation = turn.WorkingDir, &turn.Deadline, turn.Incarnation
	}
	return r.service.executions.Create(ctx, request)
}

// startKey is the idempotency key of the current generation's execution.
func (r *runner) startKey(role Role) string {
	return fmt.Sprintf("pair-%s-%s-%d", r.conv.ID, role, r.conv.Participant(role).Generation)
}

// definiteRefusal reports a Create error that proves the first attempt of
// a key stored nothing: it was refused before the insert. Any other error
// (a lost acknowledgement) may hide an accepted execution. For a replay of
// an attempt whose outcome is unknown a refusal proves nothing: that
// attempt's insert may still commit (resolveStart).
func definiteRefusal(err error) bool {
	return errors.Is(err, execution.ErrInvalidInput) || errors.Is(err, execution.ErrNotFound) ||
		errors.Is(err, execution.ErrCapacity) || errors.Is(err, execution.ErrOutputNotAdmitted) || errors.Is(err, execution.ErrUnsupportedRuntime)
}

// finishHalfStart resolves a start whose outcome is not known: one the
// previous Manager did not finish, or a Create whose answer was lost. A
// Claude start is continued with the execution it got; a Codex process
// cannot be (its handshake state was in memory), so the execution it may
// have got accepted is retired before the next generation starts. An
// unresolved replay is retried by housekeeping.
func (r *runner) finishHalfStart(role Role) {
	if r.ctx.Err() != nil {
		return // this Manager is shutting down: the next one resolves it
	}
	a := r.conv.Participant(role)
	id := a.ExecutionID
	var found *execution.Record // what the replay or lookup found of id
	if id == "" && len(a.StartArgv) > 0 {
		var resolved bool
		var replay error
		if found, resolved, replay = r.resolveStart(role); !resolved {
			// Housekeeping retries; nothing else of the participant starts. A
			// start that goes on shows its wait: why the replay
			// cannot run now, or that its outcome is unknown.
			if r.closing() || (a.State != AgentStarting && a.State != AgentRestarting) {
				r.service.logger.Warn("pair start of unknown outcome is not resolved yet", "pair_id", r.conv.ID, "role", role, "error", replay)
				return
			}
			cause := waitUnresolved
			switch {
			case errors.Is(replay, execution.ErrSandboxRecoveryRequired):
				// The earlier Create stays unresolved (a refusal now proves
				// nothing about it), but what was never written fails.
				r.recoveryRequired = [2]bool{true, true}
				r.applyRecoveryRequired(role)
			case startWaits(replay):
				cause = waitCause(replay)
			}
			r.waitForStart(role, cause, replay)
			return
		}
		if found != nil {
			id = found.ID
		}
	}
	r.halfStarts[role.index()] = false
	local := r.localHalf[role.index()]
	r.localHalf[role.index()] = false
	starting := !r.closing() && (a.State == AgentStarting || a.State == AgentRestarting)
	if id != "" && starting && found == nil && !a.ProcessEnded {
		// Saved by a previous Manager: what became of it is read first.
		found = r.lookupExecution(id)
	}
	if found != nil && found.RuntimeCapacityRejected() && starting {
		// The runtime refused it for want of room: the start
		// waits for room, with the same delay as in launch.
		live := newLiveAgent(a.Generation)
		r.live[role.index()] = live
		r.capacityRefused(role, found.ID, found.Failure)
		return
	}
	if id != "" && a.Spec.Kind == agents.Claude && !a.ProcessEnded && starting {
		// A Claude start holds no handshake: it is continued, its output
		// read from the start (a resume the CLI refused says so there),
		// once the runtime confirmed it (awaitAcceptance).
		live := newLiveAgent(a.Generation)
		r.live[role.index()] = live
		if found != nil && confirmedStartRejection(found.Status, found.Reason, found.StartedAt) {
			r.finishRejectedStart(role, *found)
			return
		}
		if found == nil || !runs(found.Status) {
			r.awaitAcceptance(role, live, id)
			return
		}
		r.recordStart(role, id)
		r.started(role, live, id)
		return
	}
	if r.closing() && id != "" && id == a.ExecutionID && !a.ProcessEnded {
		// The participant's own process may still run, and the stop waits
		// for its end (its Ending): it is read to its terminal frame like
		// any process (processEnded), not only retired.
		live := newLiveAgent(a.Generation)
		live.skipSeq, live.skip = a.Cursor+1, a.CursorSkip
		r.live[role.index()] = live
		r.attach(role, live, id, a.Cursor)
		return
	}
	if found != nil && (runs(found.Status) || found.StartedAt != nil) {
		// It ran, though it is retired now: its start is recorded.
		r.recordStart(role, found.ID)
	}
	if found != nil && (runs(found.Status) || found.Status.Terminal()) {
		// Found: no longer a wait for the Create's outcome. One
		// the runtime has not started yet (or unread) is replaced while
		// the start goes on waiting.
		if starting && found.Status.Terminal() {
			a.ProcessEnded = true
			a.forgetProcess()
		}
		if starting && confirmedStartRejection(found.Status, found.Reason, found.StartedAt) {
			r.recordStartRejection(role, found.ID, found.StartRejectionCode)
		} else {
			r.endWait(role)
			if starting && found.Status.Terminal() && found.StartedAt != nil {
				reason := found.Reason
				if reason == "" {
					reason = "process_exited"
				}
				r.recordExit(role, found.ID, exitStatus(reason, "", found.ExitCode, nil, false))
			}
		}
	}
	a.StartArgv = nil
	r.dirty = true
	r.retire(role, id)
	r.reap(role)
	if !r.closing() && (a.State == AgentStarting || a.State == AgentRestarting) {
		// A participant that was restarting keeps why (a failed handshake,
		// an exit), with its phase. The Manager restart costs no
		// restart of the budget. A start of this Manager whose answer was
		// lost keeps its own state and reason.
		state, reason := AgentRestarting, "manager_restart"
		switch {
		case local:
			state, reason = a.State, a.StateReason
		case a.State == AgentRestarting:
			reason = a.StateReason
		}
		// In a batch its Create waits for the save of its intent: a failed
		// save is retried and fails no start.
		r.batch(func() { r.startAgent(role, true, state, reason) })
		return
	}
	// A start that failed (unavailable) is not repeated; one owed meanwhile
	// (input) runs once nothing of the participant is left.
	r.startIfOwed(role)
}

// resolveStart finds what a start whose outcome is unknown created. Only
// positive evidence resolves it: the execution of its key (the replayed
// Create, or the key lookup when the stored intent no longer matches what
// V1 would send), which is then retired whether it ended or not; or a
// sandbox whose container is confirmed stopped or gone, where nothing can
// run. A refusal of the replay proves nothing about the earlier attempt.
func (r *runner) resolveStart(role Role) (found *execution.Record, resolved bool, replay error) {
	record, err := r.createExecution(role)
	if err == nil {
		return &record, true, nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	keyed, lookupErr := r.service.executions.LookupByIdempotencyKey(ctx, r.conv.OwnerID, r.conv.SessionID, r.startKey(role))
	if lookupErr == nil {
		return &keyed, true, nil
	}
	sandbox, sandboxErr := r.service.sandboxes.Get(ctx, r.conv.OwnerID, r.conv.SessionID)
	if errors.Is(sandboxErr, session.ErrNotFound) || (sandboxErr == nil && sandbox.ProcessesStopped()) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("%w (lookup: %v)", err, lookupErr)
}

// lookupExecution reads execution id, nil when it cannot be read now.
func (r *runner) lookupExecution(id string) *execution.Record {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	record, err := r.service.executions.Lookup(ctx, r.conv.OwnerID, id)
	if err != nil {
		return nil
	}
	return &record
}

// retire hands an execution V1 no longer uses to the cancellations it owes.
func (r *runner) retire(role Role, id string) {
	a := r.conv.Participant(role)
	if id == "" || slices.Contains(a.Retiring, id) {
		return
	}
	a.Retiring = append(slices.Clone(a.Retiring), id)
	r.dirty = true
}

// reap retries the owed cancellations of one agent; it reports whether every
// retired execution and every half-finished start is resolved.
func (r *runner) reap(role Role) bool {
	a := r.conv.Participant(role)
	var left []string
	for _, id := range a.Retiring {
		if !r.released(role, id) {
			left = append(left, id)
		}
	}
	if len(left) != len(a.Retiring) {
		a.Retiring = left
		r.dirty = true
		defer r.startIfOwed(role)
	}
	return len(left) == 0 && !r.halfStarts[role.index()]
}

// released reports whether a retired execution and everything it ran are
// gone: the execution does not exist, or it ended and its resources drained
// (owned until then, not only until a cancel is accepted). Until
// then V1 asks for that: the cancellation of a running execution, the
// release of what a finished one left running.
func (r *runner) released(role Role, id string) bool {
	if !r.retired[id] && !r.cancelExecution(role, id, execution.CancelUserRequested) {
		return false
	}
	if r.retired == nil {
		r.retired = map[string]bool{}
	}
	r.retired[id] = true
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	record, err := r.service.executions.Lookup(ctx, r.conv.OwnerID, id)
	switch {
	case errors.Is(err, execution.ErrNotFound):
		return true
	case err != nil || !record.Status.Terminal():
		return false
	case resourcesGone(record.ResourceState):
		return true
	}
	if err := r.service.executions.ReleaseResources(ctx, r.conv.OwnerID, id); err != nil {
		// Unconfirmed resources (a new runtime incarnation in a running
		// container) stay owned until the sandbox is stopped: said once.
		if !errors.Is(err, execution.ErrResourcesUnconfirmed) || !r.unconfirmed[id] {
			r.service.logger.Warn("conversation could not release a finished process's resources; retrying", "conversation_id", r.conv.ID, "role", role, "execution_id", id, "error", err)
		}
		if errors.Is(err, execution.ErrResourcesUnconfirmed) {
			if r.unconfirmed == nil {
				r.unconfirmed = map[string]bool{}
			}
			r.unconfirmed[id] = true
		}
	}
	return false
}

// both agents and saves the result; it reports whether nothing is left.
func (r *runner) settleOwnership() bool {
	settled := true
	for _, role := range r.conv.Roles() {
		if r.halfStarts[role.index()] {
			r.finishHalfStart(role)
		}
		if !r.reap(role) {
			settled = false
		}
	}
	if r.dirty {
		_ = r.save()
	}
	return settled
}
