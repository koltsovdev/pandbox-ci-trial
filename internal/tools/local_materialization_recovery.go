package tools

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var errManagedSolveStopped = errors.New("the interrupted managed Solve has stopped")

// ManagedSolveStopped records that the Solve ended and alias cleanup still owns the attempt.
const ManagedSolveStopped = "managed_solve_stopped"

const (
	managedRestartRecoveryBudget = 27 * time.Second
	managedRestartDrainBudget    = 2 * time.Second
	managedRestartStopSeconds    = "5"
)

type managedRecoveryAuthorityKey struct{}
type managedRecoveryAuthority func(context.Context, Artifact) error

func (w *Worker) confirmManagedRecoveryAuthority(ctx context.Context, a Artifact) error {
	slot, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot)
	if slot == nil || !slot.Recovery || slot.WorkerID != w.id || slot.BuildKey != a.BuildKey || slot.Generation != a.Generation ||
		!a.Attempt.HasManagedDrainFence() || a.Attempt.Claimant == w.id {
		return ErrWorkerOwnership
	}
	repository, ok := w.repository.(interface {
		ConfirmManagedRecoveryAuthority(context.Context, PreparationSlot, Artifact) error
	})
	if !ok {
		return ErrWorkerOwnership
	}
	return repository.ConfirmManagedRecoveryAuthority(ctx, *slot, a)
}

func (w *Worker) retireStoppedManagedBuild(ctx context.Context, a Artifact) error {
	repository, ok := w.repository.(interface {
		RetireStoppedManagedBuild(context.Context, Artifact, time.Time) (bool, error)
	})
	if !ok {
		return errors.New("managed builder recovery repository unavailable")
	}
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	retired, err := repository.RetireStoppedManagedBuild(ctx, a, w.now().UTC())
	if err != nil || !retired {
		return errors.Join(err, errors.New("managed builder recovery claim was lost"))
	}
	slog.WarnContext(ctx, "Interrupted build released for deferred image cleanup", "event", "artifact_recovery", "outcome", "cleanup_pending",
		"reason_code", ManagedSolveStopped, "artifact_key", a.BuildKey, "artifact_generation", a.Generation, "worker_id", w.id)
	return nil
}

func (a *MaterializationAttempt) HasManagedDrainFence() bool {
	return a != nil && a.Dispatched && !a.Finished && a.Candidate == nil && a.Output == nil &&
		immutableDependencyID.MatchString("sha256:"+a.BuilderContainerID)
}

func (b BuildxBuilder) cleanupDrainedManagedAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt) (bool, error) {
	return b.withDrainedManagedAttempt(ctx, a, attempt, func(ctx context.Context) (bool, error) {
		// A terminal generation cannot adopt a late canonical image. Re-read
		// each exact alias and its labels before untagging only that reference.
		for _, ref := range []string{attempt.Locator, managedOutputAlias(attempt)} {
			local, missing, err := b.inspectArtifactImage(ctx, ref)
			if err != nil {
				return false, err
			}
			if missing {
				continue
			}
			if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
				return false, err
			}
			verified, err := b.inspectAttemptReference(ctx, a, attempt, ref)
			if err != nil {
				return false, err
			}
			if local.ImageID != verified.ImageID || local.Platform != verified.Platform {
				return false, errors.New("managed cleanup alias changed after inspection")
			}
			if _, err := runOwnedCommand(ctx, exec.Command(b.buildxCLI(), "image", "rm", "--no-prune", ref)); err != nil {
				return false, err
			}
		}
		return b.confirmManagedAttemptClean(ctx, a, attempt)
	})
}

func (b BuildxBuilder) confirmManagedAttemptClean(ctx context.Context, a Artifact, attempt *MaterializationAttempt) (bool, error) {
	if err := b.cleanupAttemptAliases(ctx, a, attempt); err != nil {
		return false, err
	}
	for _, ref := range []string{attempt.Locator, managedOutputAlias(attempt)} {
		if _, missing, err := b.inspectArtifactImage(ctx, ref); err != nil {
			return false, err
		} else if !missing {
			return false, errors.New("managed attempt alias is still present")
		}
	}
	return true, nil
}

func (b BuildxBuilder) withDrainedManagedAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt, reconcile func(context.Context) (bool, error)) (bool, error) {
	return b.withManagedAttemptBuilder(ctx, a, attempt, func(ctx context.Context, m managedBuilder, before *managedBuilderContainer) (bool, error) {
		return b.reconcileDrainedManagedAttempt(ctx, a, attempt, m, before, reconcile)
	})
}

func (b BuildxBuilder) managedAttemptStopped(ctx context.Context, a Artifact) bool {
	if !b.ManagedBuilder || !a.Attempt.HasManagedDrainFence() {
		return false
	}
	_, err := b.withManagedAttemptBuilder(ctx, a, a.Attempt, func(ctx context.Context, m managedBuilder, before *managedBuilderContainer) (bool, error) {
		return b.reconcileDrainedManagedAttempt(ctx, a, a.Attempt, m, before, func(context.Context) (bool, error) {
			return false, errManagedSolveStopped
		})
	})
	return errors.Is(err, errManagedSolveStopped)
}

func (b BuildxBuilder) withManagedAttemptBuilder(ctx context.Context, a Artifact, attempt *MaterializationAttempt, check func(context.Context, managedBuilder, *managedBuilderContainer) (bool, error)) (bool, error) {
	authorize, _ := ctx.Value(managedRecoveryAuthorityKey{}).(managedRecoveryAuthority)
	budget := managedDrainBudget
	if authorize != nil {
		budget = managedRestartRecoveryBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	m, err := b.managedBuilder()
	if err != nil {
		return false, err
	}
	unlock, err := m.acquire(ctx, unix.LOCK_EX)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return false, err
	}
	_, before, engine, err := b.managedContainer(ctx)
	if err != nil {
		return false, err
	}
	if before == nil {
		return false, b.confirmManagedBuilderGone(ctx, a, attempt)
	}
	if !before.State.Running {
		if authorize != nil && before.ID == attempt.BuilderContainerID {
			return false, b.stopInterruptedManagedBuilder(ctx, a, m, before, authorize)
		}
		return false, errManagedBuilderUnavailable
	}
	if err := b.verifyRunningManagedBuilder(ctx, m, before, engine.SwapLimit); err != nil {
		return false, err
	}
	if before.ID != attempt.BuilderContainerID {
		return false, b.confirmManagedBuilderGone(ctx, a, attempt)
	}
	if before.State.StartedAt == "" {
		return false, nil
	}
	return check(ctx, m, before)
}

func (b BuildxBuilder) confirmManagedBuilderGone(ctx context.Context, a Artifact, attempt *MaterializationAttempt) error {
	if !attempt.HasManagedDrainFence() {
		return nil
	}
	if transport, err := b.localInputTransport(); err != nil || transport != nil {
		return err
	}
	id := attempt.BuilderContainerID
	out, err := runOwnedInspection(ctx, exec.Command(b.buildxCLI(), "container", "inspect", "--format", "{{.Id}}", id))
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) {
		return ctx.Err()
	}
	message := strings.ToLower(strings.TrimSpace(string(out)))
	message = strings.TrimPrefix(message, "error: ")
	message = strings.TrimPrefix(message, "error response from daemon: ")
	if message != "no such container: "+id {
		return nil
	}
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	// Docker can still finish the old --load. This proves only that the Solve
	// stopped and never authorizes discarding the attempt or its cleanup delay.
	return errManagedSolveStopped
}

func (b BuildxBuilder) reconcileDrainedManagedAttempt(ctx context.Context, a Artifact, attempt *MaterializationAttempt, m managedBuilder, before *managedBuilderContainer, reconcile func(context.Context) (bool, error)) (bool, error) {
	authorize, _ := ctx.Value(managedRecoveryAuthorityKey{}).(managedRecoveryAuthority)
	drainCtx := ctx
	stop := func() {}
	if authorize != nil {
		drainCtx, stop = context.WithTimeout(ctx, managedRestartDrainBudget)
	}
	drainErr := b.waitManagedDrain(drainCtx, m.name)
	stop()
	if drainErr != nil {
		if authorize == nil || !errors.Is(drainErr, context.DeadlineExceeded) || ctx.Err() != nil {
			return false, drainErr
		}
		running, err := b.managedSolveRunning(ctx, m.name)
		if err != nil || !running {
			return false, drainErr
		}
		return false, b.stopInterruptedManagedBuilder(ctx, a, m, before, authorize)
	}
	sameIncarnation := func() error {
		after, err := b.inspectManagedContainer(ctx, m)
		if err != nil {
			return err
		}
		if after == nil || !after.State.Running || after.ID != before.ID || after.State.StartedAt != before.State.StartedAt {
			return errors.New("managed BuildKit incarnation changed during recovery")
		}
		return b.verifyCleanupAttempt(ctx, a, attempt)
	}
	if err := sameIncarnation(); err != nil {
		return false, err
	}
	complete, err := reconcile(ctx)
	if !complete && err == nil {
		return false, nil
	}
	if confirmErr := sameIncarnation(); confirmErr != nil {
		return false, errors.Join(err, confirmErr)
	}
	if err != nil {
		return false, errors.Join(errManagedSolveStopped, err)
	}
	return complete, nil
}

// stopInterruptedManagedBuilder is reachable only from an owned recovery
// turn holding the exclusive lock. A stopped node may be left by a prior turn
// that lost the Stop reply. Its exact stopped state must be read on a new turn.
func (b BuildxBuilder) stopInterruptedManagedBuilder(ctx context.Context, a Artifact, m managedBuilder, before *managedBuilderContainer, authorize managedRecoveryAuthority) error {
	attempt := a.Attempt
	if !attempt.HasManagedDrainFence() || before.ID != attempt.BuilderContainerID {
		return errors.New("interrupted managed builder identity is unconfirmed")
	}
	if transport, err := b.localInputTransport(); err != nil || transport != nil {
		return err
	}
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	engine, err := b.inspectLocalEngine(ctx)
	if err != nil {
		return err
	}
	if engine.EngineID != attempt.EngineID || engine.Platform != a.Platform {
		return errors.New("managed BuildKit Engine changed during recovery")
	}
	if err := validateManagedContainerPolicy(m, before, engine.SwapLimit); err != nil {
		return err
	}
	if err := b.verifyManagedVolume(ctx, m); err != nil {
		return err
	}
	current, err := b.inspectManagedContainerBy(ctx, m, before.ID)
	if err != nil || current == nil || current.State.StartedAt != before.State.StartedAt || current.State.Running != before.State.Running {
		return errors.New("managed BuildKit incarnation changed before recovery")
	}
	if err := authorize(ctx, a); err != nil {
		return err
	}
	if current.State.Running {
		if _, err := runOwnedCommand(ctx, exec.Command(b.buildxCLI(), "container", "stop", "--time", managedRestartStopSeconds, current.ID)); err != nil {
			return errors.New("managed BuildKit stop was not confirmed")
		}
		stopped, err := b.inspectManagedContainerBy(ctx, m, current.ID)
		if err != nil || stopped == nil || stopped.State.Running || stopped.State.StartedAt != current.State.StartedAt {
			return errors.New("managed BuildKit stopped state was not confirmed")
		}
	}
	if err := b.verifyCleanupAttempt(ctx, a, attempt); err != nil {
		return err
	}
	if err := authorize(ctx, a); err != nil {
		return err
	}
	// Leave the old builder and its cache attached for the rollback window.
	// The previous Worker can start them again under its normal authority.
	return errManagedSolveStopped
}
