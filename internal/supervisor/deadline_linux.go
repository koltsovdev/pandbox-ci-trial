//go:build linux

package supervisor

import (
	"context"
	"sync/atomic"
	"time"
)

func executionDeadlineContext(parent context.Context, deadline, accepted, now time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(parent)
	}
	remaining := deadline.Sub(now)
	// A backwards wall-clock jump must not grant more than the original budget.
	if !accepted.IsZero() && remaining > deadline.Sub(accepted) {
		remaining = deadline.Sub(accepted)
	}
	return context.WithTimeout(parent, remaining)
}

func expiredBeforeLaunch(cfg Config) (Result, error) {
	now := time.Now().UTC()
	deadline := cfg.DeadlineAt.UTC()
	state := State{ResourceID: cfg.ResourceID, RuntimeIncarnation: cfg.RuntimeIncarnation, Mode: cfg.Mode,
		Status: "ended", RootExited: true, ExitCode: intPointer(124), RootEndedAt: &now, EndedAt: &now,
		OutputBarrier: true, OutputEndedAt: &now, Reason: "deadline_exceeded", DeadlineAt: &deadline, StartedAt: now}
	if err := writeState(cfg.StatePath, state); err != nil {
		return Result{}, err
	}
	notifyLifecycle(cfg.Control, "resource_drained", state, "")
	return Result{ExitCode: 124, Reason: "deadline_exceeded"}, nil
}

// Keep the real process owner alive, but expose bounded confirmation failure.
// SIGKILL delivery is not a wait result (e.g. a task in uninterruptible sleep).
func awaitRootConfirmation(cfg Config, state *State, results <-chan error) error {
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case err := <-results:
			return err
		case <-timer.C:
			state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
			_ = writeState(cfg.StatePath, *state)
			notifyLifecycle(cfg.Control, "termination_unconfirmed", *state, "termination_unconfirmed")
		}
	}
}

type rootCompletion struct{ at time.Time }

func observeRootBoundary(parent, run context.Context, cfg Config, results chan error, completion *atomic.Pointer[rootCompletion]) (string, error) {
	select {
	case err := <-results:
		if parent.Err() == nil && !cfg.DeadlineAt.IsZero() {
			if due, ok := run.Deadline(); ok {
				if done := completion.Load(); done != nil && done.at.After(due) {
					results <- err
					return "deadline_exceeded", nil
				}
			}
		}
		return "", err
	case <-cfg.Cancel:
		return "execution_cancelled", nil
	case <-run.Done():
		if parent.Err() == nil && !cfg.DeadlineAt.IsZero() {
			// Scheduler delay or a blocked observer cannot turn an already observed
			// on-time root completion into an execution timeout.
			if done := completion.Load(); done != nil {
				if due, ok := run.Deadline(); ok && !done.at.After(due) {
					return "", <-results
				}
			}
			return "deadline_exceeded", nil
		}
		return "runtime_stopped", nil
	}
}
