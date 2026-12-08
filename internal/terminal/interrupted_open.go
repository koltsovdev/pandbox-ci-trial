package terminal

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const startFailureManagerRestart = "manager_restart"

// The runtime checks this grammar before accepting terminal.open. The API
// also permits older persisted operation keys outside this grammar.
var runtimeOpenOperationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type interruptedOpenOutcome uint8

const (
	openOwnerObserved interruptedOpenOutcome = iota
	interruptedOpenRetry
	interruptedOpenProjected
)

func (s *Service) canResumeWorkspaceOpen(sandbox session.Record, record Record) bool {
	if sandbox.InitialTerminal != nil && sandbox.ID == record.SessionID && sandbox.OwnerID == record.OwnerID &&
		sandbox.InitialTerminal.OperationID == record.OperationID {
		return true
	}
	_, local := s.localOpenStarts.Load(record.ID)
	return local
}

func isUnstartedCloseFence(remote runtimeTerminal) bool {
	return remote.Status == StateEnded && remote.Closed && remote.EndReason == EndUserTerminated &&
		remote.StartedAt == nil && remote.StopRequestedAt == nil
}

func (s *Service) finishInterruptedOpen(ctx context.Context, target RuntimeTarget, record Record, remote runtimeTerminal) (interruptedOpenOutcome, error) {
	if remote.ID != "" && !isUnstartedCloseFence(remote) {
		return openOwnerObserved, nil
	}

	// Reconciliation can be working from a stale inventory after a local open
	// has finished or a user has requested a close. Neither needs this fence.
	current, err := s.repository.TerminalByID(ctx, record.ID)
	if err != nil {
		return interruptedOpenRetry, err
	}
	_, local := s.localOpenStarts.Load(record.ID)
	if local || current.State != StateStarting || current.CloseOperationID != "" ||
		current.Generation != record.Generation || current.RuntimeIncarnation != target.Sandbox.RuntimeIncarnation {
		return interruptedOpenRetry, nil
	}

	var launchRejected bool
	if remote.ID == "" {
		// Docker claims this Manager's authority before the inspection. An
		// admitted open already has an owner that inspect waits for, and an old
		// generation cannot admit a new one after the claim.
		if err := s.checkMutation(); err != nil {
			return interruptedOpenRetry, err
		}
		fenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		remote, err = s.requestTermination(fenceCtx, target, current, "manager-restart-"+current.ID, true)
		cancel()
		// A missing owner and an exact runtime grammar rejection prove that
		// this persisted key could never have admitted an open. Other failures
		// leave the row starting until inspection confirms a durable fence.
		launchRejected = appRuntime.IsAgentError(err, "invalid_terminal") &&
			len(current.OperationID) > 0 && len(current.OperationID) <= 256 &&
			!runtimeOpenOperationID.MatchString(current.OperationID)
		if err != nil && !launchRejected {
			return interruptedOpenRetry, err
		}
	}
	if !launchRejected && (!isUnstartedCloseFence(remote) ||
		remote.ID != current.ID || remote.Generation != current.Generation ||
		remote.RuntimeIncarnation != current.RuntimeIncarnation ||
		remote.OperationID != current.OperationID || remote.SpecFingerprint != current.RequestFingerprint ||
		remote.ProcessProfileID != current.ProcessProfileID || remote.ProcessProfileDigest != current.ProcessProfileDigest) {
		return interruptedOpenRetry, errors.New("runtime did not confirm the fence for the interrupted terminal open")
	}

	now := s.now().UTC()
	endedAt := now
	if remote.EndedAt != nil {
		endedAt = *remote.EndedAt
	}
	updated, err := s.transition(ctx, current.ID, StateStarting, StateEnded, map[string]any{
		"end_reason": EndStartFailed, "start_failure_stage": startFailureManagerRestart,
		"ended_at": endedAt, "detected_at": now,
	})
	if err != nil || !updated {
		return interruptedOpenRetry, err
	}
	s.logger.WarnContext(ctx, "terminal start interrupted", "event", "terminal_start_failed",
		"terminal_id", diagnostics.ID(current.ID), "operation_id", diagnostics.ID(current.OperationID),
		"stage", startFailureManagerRestart)
	s.audit.Record(observability.Event{
		Action: "terminal_ended", SandboxID: current.SessionID,
		ResourceType: "terminal", ResourceID: current.ID,
		RuntimeIncarnation: current.RuntimeIncarnation, OperationID: current.OperationID,
		OccurredAt: now, Reason: string(EndStartFailed), Stage: startFailureManagerRestart, Outcome: "interrupted",
	})
	s.notifySession(current)
	return interruptedOpenProjected, nil
}
