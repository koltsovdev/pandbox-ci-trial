package execution

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// reconcileProvider decides from the durable record and the Sandbox what one
// provider execution needs next, then performs that write: retire it, start a
// due retry, or admit, submit and monitor its current attempt.
func (s *Service) reconcileProvider(ctx context.Context, sandbox session.Record, r Record) error {
	release := s.lockProvider(r.ID)
	defer release()
	current, err := s.readProviderLocked(ctx, r.ID)
	if err != nil || current.Status.Terminal() {
		return err
	}
	if outcome, retire := providerRetirement(current, sandbox, s.now()); retire {
		return s.retireProvider(ctx, sandbox, current, outcome)
	}
	if providerWorkBlocked(current, sandbox) || s.hasLiveMonitor(current.ID) {
		return nil
	}
	admitted, proceed, err := s.admitProvider(ctx, sandbox, current)
	if !proceed {
		return err
	}
	return s.driveProvider(ctx, sandbox, admitted)
}

// providerRetirement decides whether reconciliation can no longer continue an
// execution: a durable wait in a committed close, any attempt whose runtime is
// gone (StateLost, written by loseProviderRuntime), and a wait past its deadline.
func providerRetirement(r Record, sandbox session.Record, now time.Time) (providerOutcome, bool) {
	waiting := r.Status == StateRetryWaiting
	switch {
	case waiting && providerSessionClosing(sandbox):
		return providerOutcome{status: StateCanceled, reason: providerReasonSessionClosed, phase: providerPhaseCanceled}, true
	case providerRuntimeLost(r, sandbox):
		return providerOutcome{status: StateLost, phase: providerPhaseLost}, true
	case waiting && r.DeadlineAt != nil && !r.DeadlineAt.After(now):
		return providerDeadlineOutcome, true
	}
	return providerOutcome{}, false
}
func (s *Service) retireProvider(ctx context.Context, sandbox session.Record, r Record, outcome providerOutcome) error {
	if outcome.status == StateLost {
		return s.loseProviderRuntime(ctx, r, sandbox)
	}
	_, err := s.endProvider(ctx, r, outcome)
	if err == nil {
		s.finishAgentOwnership(r.ID)
	}
	return err
}

// Pending workspace cleanup and an incompatible runtime block a process; a wait
// owns none and decides on readiness itself.
func providerWorkBlocked(r Record, sandbox session.Record) bool {
	return r.Status != StateRetryWaiting && (sandbox.PendingWorkspaceCleanup() || sandbox.Status == session.StateIncompatible)
}

// admitProvider takes the admission an execution needs to make progress: a due
// wait becomes the next attempt's dispatch intent, queued work reserves a slot
// and dispatched work restores its reservation. proceed is false when the
// execution has nothing to submit now.
func (s *Service) admitProvider(ctx context.Context, sandbox session.Record, r Record) (admitted Record, proceed bool, err error) {
	switch r.Status {
	case StateRetryWaiting:
		return s.startDueProviderAttempt(ctx, sandbox, r)
	case StateQueued:
		acquired, reserveErr := s.reserve(r.ID, r.SessionID, true)
		return r, reserveErr == nil && acquired, nil
	}
	s.restoreProviderReservation(r)
	return r, true, nil
}

type providerWaitStep int

const (
	providerWaitNotDue providerWaitStep = iota
	providerWaitBlocked
	providerWaitRuntimeChanged
	providerWaitDue
)

// providerWaitStepFor decides what a durable wait can do now. A Sandbox that is
// not ready for work holds only a due wait; it never spends an attempt.
func providerWaitStepFor(r Record, sandbox session.Record, now time.Time) providerWaitStep {
	due := r.Provider.NextAttemptAt != nil && !now.Before(*r.Provider.NextAttemptAt)
	admits := providerSessionAdmits(sandbox)
	switch {
	case !admits && due:
		return providerWaitBlocked
	case !admits:
		return providerWaitNotDue
	case r.RuntimeIncarnation != sandbox.RuntimeIncarnation:
		return providerWaitRuntimeChanged
	case !due:
		return providerWaitNotDue
	}
	return providerWaitDue
}
func providerSessionAdmits(sandbox session.Record) bool {
	recovering := sandbox.Lifecycle.SchemaVersion == session.LifecycleSchemaVersion && sandbox.Lifecycle.ResourcesRecoveredGeneration != sandbox.Lifecycle.OwnerGeneration
	return sandbox.IsReadyForWork() && !sandbox.PendingWorkspaceCleanup() && !recovering
}
func (s *Service) startDueProviderAttempt(ctx context.Context, sandbox session.Record, r Record) (Record, bool, error) {
	// A fresh waiting projection confirms that a previously uncertain intent
	// did not commit; it owns no process slot.
	s.releaseReservation(r.ID)
	switch providerWaitStepFor(r, sandbox, s.now()) {
	case providerWaitBlocked:
		s.holdProvider(r.ID, providerHeldByReadiness)
		return r, false, nil
	case providerWaitRuntimeChanged:
		_, err := s.endProvider(ctx, r, providerOutcome{status: StateLost, reason: providerReasonRuntimeLost, phase: providerPhaseLost})
		return r, false, err
	case providerWaitNotDue:
		return r, false, nil
	}
	// Reconfirm the previous process fence immediately before allocating a new ID.
	if !s.providerFenceDrained(ctx, sandbox, r) {
		s.holdProvider(r.ID, providerHeldByFence)
		return r, false, nil
	}
	if !s.reserveProviderRetry(r.ID, r.SessionID) {
		return r, false, nil
	}
	return s.persistRetryIntent(ctx, sandbox, r)
}
func (s *Service) persistRetryIntent(ctx context.Context, sandbox session.Record, waiting Record) (Record, bool, error) {
	intent := waiting
	intent.Provider = nextProviderAttempt(waiting)
	dispatching, err := s.saveProvider(ctx, intent, StateDispatching, map[string]any{"output_complete": false, "resource_state": "unknown"})
	if err != nil {
		// The write or its readback may have committed. Keep admission until the
		// next durable read distinguishes waiting from a dispatch intent.
		s.startAgentMonitor(sandbox, waiting)
		return dispatching, false, err
	}
	s.providerLog(ctx, "provider_retry_started", dispatching)
	return dispatching, true, nil
}

// nextProviderAttempt allocates the next runtime attempt; its output follows the
// previous attempt's journal in the aggregate cursor.
func nextProviderAttempt(r Record) *ProviderState {
	p := cloneProvider(r.Provider)
	p.Attempt++
	p.NextAttemptAt = nil
	p.Phase = providerPhaseStarted
	previous := p.Attempts[len(p.Attempts)-1]
	p.Attempts = append(p.Attempts, ProviderAttempt{ID: providerAttemptID(r, p.Attempt), Offset: previous.Offset + previous.LatestCursor})
	return p
}

// driveProvider persists queued work's dispatch intent and submits the current
// attempt. Repeated submission is safe even after a lost ACK: the immutable
// attempt key is durable before transport and is never incremented here. A
// monitor then owns any nonterminal result.
func (s *Service) driveProvider(ctx context.Context, sandbox session.Record, r Record) error {
	if r.Status == StateQueued {
		dispatching, err := s.saveProvider(ctx, r, StateDispatching, map[string]any{"runtime_incarnation": sandbox.RuntimeIncarnation})
		if err != nil {
			s.startAgentMonitor(sandbox, r)
			return err
		}
		r = dispatching
	}
	var err error
	if r.Status == StateDispatching {
		submitted, submitErr := s.submitProviderAttemptLocked(ctx, sandbox, r)
		if submitErr != nil {
			err = submitErr
		} else {
			r = submitted
		}
	}
	if !r.Status.Terminal() {
		s.startAgentMonitor(sandbox, r)
	} else {
		s.releaseReservation(r.ID)
	}
	return err
}
