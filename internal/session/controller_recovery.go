package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// OutputGrantRecovery binds the output-storage grant of a recovered sandbox
// to its confirmed new runtime incarnation, keeping the grant's size and any
// pending allocation. A contradiction between the grant and the live runtime
// is a *RecoveryRequiredError; any other error is retried.
// ErrOutputStorageUnavailable: the runtime keeps the grant but cannot store
// output; retried, and named as the reason if the recovery runs out of time.
type OutputGrantRecovery interface {
	RecoverOutputGrant(context.Context, Record) error
}

// ErrOutputStorageUnavailable: a recovered runtime keeps the output grant
// but reports that it cannot store execution output.
var ErrOutputStorageUnavailable = errors.New("runtime output storage unavailable")

// SetOutputGrantRecovery installs the output-grant step of recovery.
func (c *Controller) SetOutputGrantRecovery(grants OutputGrantRecovery) {
	c.recoveryMu.Lock()
	c.outputGrants = grants
	c.recoveryMu.Unlock()
}

func (c *Controller) outputGrantRecovery() OutputGrantRecovery {
	c.recoveryMu.RLock()
	defer c.recoveryMu.RUnlock()
	return c.outputGrants
}

// errRestartedInPlace marks a runtime loss observed in a running container:
// a new runtime incarnation without a stop of the container is no proof
// that the processes of the previous one ended.
var errRestartedInPlace = errors.New("sandbox runtime changed in a running container")

// recoveryEligible: a sandbox that was ready before, is not being deleted and
// was not stopped deliberately as incompatible, on a runtime that can start a
// retained container.
func (c *Controller) recoveryEligible(record Record) bool {
	if !c.retainedSandbox(record) {
		return false
	}
	switch record.Status {
	case StateReady, StateRunning:
		return true
	case StateFailed:
		// Failed with a confirmed stop of its container (one an earlier
		// release saved, or the one the observation that confirms the stop
		// is saving now, also for a sandbox that failed earlier without a
		// stop proof), or within recovery. A failed sandbox without either
		// is not started.
		return record.Lifecycle.RuntimeStoppedAt != nil || record.Lifecycle.Recovery != nil
	}
	return false
}

// recoveringFailure is the failure of a sandbox while it recovers. It is
// saved only together with a recovery in progress and is replaced when that
// recovery ends.
const recoveringFailure = "sandbox container stopped; see recovery for the state of its automatic recovery"

// recoveryFailure is the failure saved with a recovery state: the marker
// while it recovers, the verdict's own message once it stopped, reason
// otherwise.
func recoveryFailure(rec *RecoveryLifecycle, reason string) string {
	switch {
	case rec == nil:
		return reason
	case rec.State == RecoveryRecovering:
		return recoveringFailure
	case rec.State == RecoveryRequired && rec.Message != "":
		return rec.Message
	}
	return reason
}

// inPlaceLoss marks a runtime loss seen through the runtime agent of a
// container Inspect saw running: unless the container was meanwhile seen
// stopped or missing, it changed in place, which proves no stop.
func inPlaceLoss(err error) error {
	if errors.Is(err, appRuntime.ErrSandboxContainerStopped) || errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		return err
	}
	return errors.Join(errRestartedInPlace, err)
}

// recoveryInterrupted: an earlier release wrote this sandbox's lifecycle
// while it recovered, without the recovery it does not know, and no stop
// proof is left (its runtime was started again, or a start of it may have
// happened). Nothing says which start ran or whether its processes ended,
// so the recovery does not continue. With a stop proof the ordinary
// observation recovers it again.
func (c *Controller) recoveryInterrupted(record Record) bool {
	return record.Status == StateFailed && record.Failure == recoveringFailure && record.Lifecycle.Recovery == nil &&
		record.Lifecycle.RuntimeStoppedAt == nil && c.retainedSandbox(record)
}

// stopInterruptedRecovery says that the interrupted recovery needs a
// person; nothing is started or stopped.
func (c *Controller) stopInterruptedRecovery(record Record) error {
	now := c.now().UTC()
	message := "automatic recovery of the sandbox was interrupted by an earlier release and cannot continue safely"
	rec := requiredRecovery(&RecoveryLifecycle{Trigger: "container_stopped", Generation: c.generation, StartedAt: now, Deadline: now}, RecoveryInterrupted, message, now)
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Recovery = rec
	lifecycle.NextAttemptAt = nil
	reachable := false
	_, applied, err := c.commit(record, "", LifecyclePatch{Failure: &message, RuntimeReachable: &reachable, Lifecycle: lifecycle})
	if err == nil && applied {
		c.audit(LifecycleObservation{Action: "sandbox_recovery_required", SessionID: record.ID, Reason: RecoveryInterrupted, Outcome: "required"})
	}
	return err
}

// retainedSandbox: a sandbox that was ready before, is not being deleted and
// was not stopped as incompatible, on a runtime that can start a retained
// container.
func (c *Controller) retainedSandbox(record Record) bool {
	if _, ok := c.sandbox.(appRuntime.RetainedRuntime); !ok {
		return false
	}
	return record.FirstReadyAt != nil && record.ContainerID != "" && record.Lifecycle.PendingDelete == nil && record.Lifecycle.Delete == nil && record.Lifecycle.Incompatibility == nil
}

// recoveryAfterLoss is the recovery state saved with a runtime loss.
func (c *Controller) recoveryAfterLoss(record Record, cause error, confirmedStopped bool, now time.Time) *RecoveryLifecycle {
	previous := record.Lifecycle.Recovery
	keep := func() *RecoveryLifecycle {
		if previous == nil {
			return nil
		}
		value := previous.clone()
		return &value
	}
	if previous != nil && previous.State != RecoveryCompleted {
		// A recovery in progress continues; a stopped one stays stopped until a
		// new bounded cycle is allowed (rearmRecovery).
		return keep()
	}
	// A sandbox an earlier release failed for a loss, without a stop proof,
	// gets a verdict for what is observed now. A start needs the stop proof
	// this loss saves: a confirmed stopped container (below).
	verdictOnly := !c.recoveryEligible(record)
	if verdictOnly && (record.Status != StateFailed || !c.retainedSandbox(record)) {
		return keep()
	}
	trigger := "container_stopped"
	switch {
	case errors.Is(cause, appRuntime.ErrSandboxContainerMissing):
		trigger = "container_missing"
	case !confirmedStopped:
		trigger = "runtime_changed"
	}
	rec := &RecoveryLifecycle{State: RecoveryRecovering, Trigger: trigger, Stage: recoverySettlePrevious, Generation: c.generation, StartedAt: now, Deadline: now.Add(recoveryWindow)}
	if previous != nil && previous.CompletedAt != nil && now.Sub(*previous.CompletedAt) < recoveryIncidentWindow {
		// Stopped again shortly after a recovery: the same incident.
		rec.Starts = previous.Starts
	}
	switch {
	case errors.Is(cause, appRuntime.ErrSandboxContainerMissing):
		return requiredRecovery(rec, RecoveryContainerMissing, "the sandbox container is missing; automatic recovery does not replace it", now)
	case confirmedStopped:
		// The stop proof is saved with this loss: also a sandbox an earlier
		// release failed without one is recovered now.
		return rec
	case errors.Is(cause, errRestartedInPlace):
		return requiredRecovery(rec, RecoveryRestartedInPlace, "the sandbox runtime changed while its container kept running; automatic recovery cannot prove that its previous processes ended", now)
	case errors.Is(cause, appRuntime.ErrSandboxIdentityMismatch):
		return requiredRecovery(rec, RecoveryIdentityMismatch, "the sandbox container does not match this sandbox; automatic recovery does not start it", now)
	}
	return keep()
}

func requiredRecovery(rec *RecoveryLifecycle, reason, message string, now time.Time) *RecoveryLifecycle {
	rec.State, rec.ReasonCode, rec.Message, rec.Stage = RecoveryRequired, reason, message, ""
	rec.RequiredAt = &now
	return rec
}

// advanceRecovery drives a recovery. handled is false when the ordinary
// observation applies: a finished recovery, or a runtime restarted in place
// without a stop proof, observed for the stop that would prove its
// processes ended. Once that stop is proven it stays required: the previous
// incarnation's owners are settled and no new cycle begins by itself.
func (c *Controller) advanceRecovery(record Record) (handled bool, err error) {
	rec := record.Lifecycle.Recovery
	switch rec.State {
	case RecoveryRequired:
		switch {
		case rec.StopPending:
			return true, c.stopAfterRequired(record)
		case rec.ReasonCode == RecoveryRestartedInPlace && record.Lifecycle.RuntimeStoppedAt == nil:
			return false, nil
		case (rec.ReasonCode == RecoveryStartFailed || rec.ReasonCode == RecoveryDeadlineExceeded) && rec.Generation != c.generation:
			return true, c.rearmRecovery(record)
		}
		return true, c.settleRequired(record)
	case RecoveryRecovering:
		return true, c.stepRecovery(record)
	}
	return false, nil
}

// settleRequired reconciles the owners of a stopped runtime once per
// Manager generation while its stop proof holds, then leaves the sandbox
// unscheduled: nothing in it starts by itself any more.
func (c *Controller) settleRequired(record Record) error {
	l := record.Lifecycle.Clone()
	if l.RuntimeStoppedAt != nil && l.ResourcesRecoveredGeneration != c.generation {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err := c.recoverResources(ctx, record)
		cancel()
		if err != nil {
			return c.retry(record, "", StepObserveReady, err)
		}
		l.ResourcesRecoveredGeneration = c.generation
	} else if l.NextAttemptAt == nil {
		return nil
	}
	l.NextAttemptAt = nil
	l.Retry = RetryState{}
	_, _, err := c.commit(record, "", LifecyclePatch{Lifecycle: l})
	return err
}

// rearmRecovery begins one new bounded cycle after a recovery that stopped
// for its time or start limit, once per Manager generation.
func (c *Controller) rearmRecovery(record Record) error {
	now := c.now().UTC()
	previous := record.Lifecycle.Recovery
	failure := recoveringFailure
	return c.saveRecovery(record, LifecyclePatch{Failure: &failure}, func(l *Lifecycle, rec *RecoveryLifecycle) {
		*rec = RecoveryLifecycle{State: RecoveryRecovering, Trigger: previous.Trigger, Stage: recoverySettlePrevious, Generation: c.generation, StartedAt: now, Deadline: now.Add(recoveryWindow),
			PreviousIncarnation: previous.PreviousIncarnation, PreviousStoppedAt: cloneTime(previous.PreviousStoppedAt)}
	})
}

func (c *Controller) stepRecovery(record Record) error {
	rec := record.Lifecycle.Recovery
	if !c.now().UTC().Before(rec.Deadline) {
		return c.recoveryStop(record, RecoveryDeadlineExceeded, deadlineMessage(record))
	}
	switch rec.Stage {
	case recoverySettlePrevious:
		return c.recoverySettle(record)
	case recoveryInspect:
		return c.recoveryInspect(record)
	case recoveryStartServices:
		return c.recoveryStartServices(record)
	case recoveryStartWorkspace:
		return c.recoveryStartWorkspace(record)
	case recoveryVerifyRuntime:
		return c.recoveryVerifyRuntime(record)
	case recoveryPublishContext:
		return c.recoveryPublishContext(record)
	case recoveryOutputGrant:
		return c.recoveryOutputGrant(record)
	case recoveryResources:
		return c.recoveryFinish(record)
	}
	return fmt.Errorf("unknown recovery stage %q", rec.Stage)
}

// recoveryRetryOutputStorage is the retry reason of an output grant step
// whose runtime keeps the grant but cannot store output.
const recoveryRetryOutputStorage = "output_storage_unavailable"

// deadlineMessage says why a recovery ran out of time when the last retry
// of its current step tells it: a runtime that cannot store output.
func deadlineMessage(record Record) string {
	if record.Lifecycle.Recovery.Stage == recoveryOutputGrant && record.Lifecycle.Retry.Reason == recoveryRetryOutputStorage {
		return "the recovered sandbox runtime cannot store execution output; automatic recovery stopped at its time limit"
	}
	return "the sandbox did not recover within its time limit; automatic recovery stopped"
}

// saveRecovery commits mutate's change of the lifecycle and its recovery and
// continues at once.
func (c *Controller) saveRecovery(record Record, patch LifecyclePatch, mutate func(*Lifecycle, *RecoveryLifecycle)) error {
	l := record.Lifecycle.Clone()
	mutate(&l, l.Recovery)
	patch.Lifecycle = immediate(l, c.now)
	return c.commitAndNotify(record, "", patch)
}

// waitRecovery commits mutate's change and continues after delay.
func (c *Controller) waitRecovery(record Record, delay time.Duration, mutate func(*Lifecycle, *RecoveryLifecycle)) error {
	l := record.Lifecycle.Clone()
	mutate(&l, l.Recovery)
	next := c.now().UTC().Add(delay)
	l.NextAttemptAt = &next
	_, _, err := c.commit(record, "", LifecyclePatch{Lifecycle: l})
	return err
}

func (c *Controller) recoveryRetry(record Record, err error) error {
	return c.retry(record, "", StepObserveReady, err)
}

// retainedIdentity is the durable identity of the workspace container
// without a runtime incarnation: recovery verifies the container and its
// owner, then adopts the incarnation the started runtime reports.
func retainedIdentity(record Record) appRuntime.Sandbox {
	identity := record.RuntimeIdentity()
	identity.RuntimeIncarnation = ""
	return identity
}

// recoverySettle confirms that the workspace is stopped and settles every
// owner of the previous incarnation while that stop proof holds: executions
// and terminals end, and what finished executions left running is released.
func (c *Controller) recoverySettle(record Record) error {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	sandbox, err := c.sandbox.Inspect(ctx, record.ContainerID)
	switch {
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing):
		return c.recoveryStop(record, RecoveryContainerMissing, "the sandbox container is missing; automatic recovery does not replace it")
	case err != nil:
		return c.recoveryRetry(record, err)
	case !matchesDurableWorkspace(record, sandbox):
		return c.recoveryStop(record, RecoveryIdentityMismatch, "the sandbox container does not match this sandbox; automatic recovery does not start it")
	}
	if rejected := appRuntime.RuntimeCompatibility(sandbox.RuntimeProtocol, sandbox.RuntimeContract); rejected != nil {
		record.Lifecycle.Recovery = nil
		return c.retainIncompatible(record, *rejected)
	}
	if sandbox.Running {
		return c.recoveryStop(record, RecoveryRestartedInPlace, "the sandbox container runs again without this recovery having started it; automatic recovery cannot prove that its previous processes ended")
	}
	if record.Lifecycle.RuntimeStoppedAt == nil {
		now := c.now().UTC()
		return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, _ *RecoveryLifecycle) { l.RuntimeStoppedAt = &now })
	}
	if err := c.recoverResources(ctx, record); err != nil {
		return c.recoveryRetry(record, fmt.Errorf("settle previous runtime: %w", err))
	}
	return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
		l.ResourcesRecoveredGeneration = c.generation
		l.Retry = RetryState{}
		rec.Stage = recoveryInspect
	})
}

// classifyRetained maps an observation failure to a recovery stop reason;
// "" is a temporary failure.
func classifyRetained(err error, service bool) (string, string) {
	switch {
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing) && service:
		return RecoveryServiceContainerMissing, "a service container of the sandbox is missing; automatic recovery does not replace it"
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing):
		return RecoveryContainerMissing, "the sandbox container is missing; automatic recovery does not replace it"
	case errors.Is(err, appRuntime.ErrRetainedVolumeMissing):
		return RecoveryVolumeMissing, "a volume of the sandbox is missing; automatic recovery does not start it with an empty one"
	case errors.Is(err, appRuntime.ErrRetainedVolumeChanged):
		return RecoveryVolumeMismatch, "a volume of the sandbox is not the one it had; automatic recovery stopped"
	case errors.Is(err, appRuntime.ErrSandboxIdentityMismatch):
		return RecoveryIdentityMismatch, "a container of the sandbox does not match this sandbox; automatic recovery does not start it"
	case errors.Is(err, appRuntime.ErrSandboxOutsidePool):
		return RecoveryIdentityMismatch, "the sandbox was created outside the shared resource limit; it can be closed but is not started outside the limit"
	case errors.Is(err, appRuntime.ErrResourcePoolBlocked):
		// The pool waits for the owner to close the sandboxes it lists;
		// a temporary refusal is retried like any other start failure.
		return RecoveryStartFailed, "the shared sandbox resource limit waits for other sandboxes to be closed; automatic recovery does not start the sandbox outside it"
	}
	return "", ""
}

func (c *Controller) stopOrRetry(record Record, err error, service bool) error {
	if reason, message := classifyRetained(err, service); reason != "" {
		return c.recoveryStop(record, reason, message)
	}
	return c.recoveryRetry(record, err)
}

// recoveryInspect records the volumes of the workspace and its services
// before anything is started: the same volumes must be mounted after.
func (c *Controller) recoveryInspect(record Record) error {
	retained := c.sandbox.(appRuntime.RetainedRuntime)
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()
	workspace, err := retained.InspectRetainedWorkspace(ctx, retainedIdentity(record))
	if err != nil {
		return c.stopOrRetry(record, err, false)
	}
	if workspace.Sandbox.Running {
		return c.recoveryStop(record, RecoveryRestartedInPlace, "the sandbox container runs again without this recovery having started it; automatic recovery cannot prove that its previous processes ended")
	}
	volumes := append([]appRuntime.RetainedVolume(nil), workspace.Volumes...)
	for index, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
		if step.ContainerID == "" || !step.Ready {
			continue
		}
		spec, specErr := frozenServiceSpec(record, index)
		if specErr != nil {
			return c.recoveryStop(record, RecoveryIdentityMismatch, "a service of the sandbox has no frozen identity; automatic recovery stopped")
		}
		spec.ContainerID = step.ContainerID
		service, err := retained.InspectRetainedService(ctx, spec)
		if err != nil {
			return c.stopOrRetry(record, err, true)
		}
		volumes = append(volumes, service.Volumes...)
	}
	return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) {
		rec.Volumes, rec.Stage, rec.ServiceIndex, rec.ServiceSince = volumes, recoveryStartServices, 0, nil
	})
}

// recoveryStartServices starts each service container through the ordinary
// readiness observation, which starts a stopped service.
func (c *Controller) recoveryStartServices(record Record) error {
	rec := record.Lifecycle.Recovery
	steps := record.Lifecycle.Provision.Spec.ServiceSteps
	index := rec.ServiceIndex
	for index < len(steps) && (steps[index].ContainerID == "" || !steps[index].Ready) {
		index++
	}
	if index >= len(steps) {
		return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) {
			rec.Stage, rec.ServiceIndex, rec.ServiceSince = recoveryStartWorkspace, 0, nil
		})
	}
	services, err := c.serviceRuntime()
	if err != nil {
		return c.recoveryRetry(record, err)
	}
	spec, err := frozenServiceSpec(record, index)
	if err != nil {
		return c.recoveryStop(record, RecoveryIdentityMismatch, "a service of the sandbox has no frozen identity; automatic recovery stopped")
	}
	spec.ContainerID = steps[index].ContainerID
	retained := c.sandbox.(appRuntime.RetainedRuntime)
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()
	observed, err := retained.InspectRetainedService(ctx, spec)
	if err != nil {
		return c.stopOrRetry(record, err, true)
	}
	if !appRuntime.RetainedVolumesMatch(rec.Volumes, observed.Volumes, steps[index].ID) {
		return c.recoveryStop(record, RecoveryVolumeMismatch, "a service volume of the sandbox is not the one it had; automatic recovery stopped")
	}
	ready, readyErr := services.ObserveServiceReady(ctx, spec)
	if readyErr == nil && ready.Outcome == appRuntime.OutcomeConfirmed {
		after, err := retained.InspectRetainedService(ctx, spec)
		if err != nil {
			return c.stopOrRetry(record, err, true)
		}
		if !appRuntime.RetainedVolumesMatch(rec.Volumes, after.Volumes, steps[index].ID) {
			return c.recoveryStop(record, RecoveryVolumeMismatch, "a service volume of the sandbox changed when it started; automatic recovery stopped")
		}
		return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
			step := &l.Provision.Spec.ServiceSteps[index]
			step.Health, step.HealthFailures, step.ObservedAt = "ready", 0, ready.ObservedAt
			rec.ServiceIndex, rec.ServiceSince = index+1, nil
		})
	}
	if readyErr != nil {
		c.logger.Warn("recovery service start pending", "session_id", record.ID, "service_id", steps[index].ID, "error", readyErr)
	}
	now := c.now().UTC()
	if rec.ServiceSince != nil && !now.Before(rec.ServiceSince.Add(recoveryServiceWait)) {
		// The same bounded wait as for a ready sandbox: the service is
		// degraded and the sandbox recovers without it.
		return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
			step := &l.Provision.Spec.ServiceSteps[index]
			step.Health, step.HealthFailures = "degraded", 3
			rec.ServiceIndex, rec.ServiceSince = index+1, nil
		})
	}
	return c.waitRecovery(record, 2*time.Second, func(_ *Lifecycle, rec *RecoveryLifecycle) {
		if rec.ServiceSince == nil {
			rec.ServiceSince = &now
		}
	})
}

// recoveryStartWorkspace starts the workspace container. The intent of each
// start is saved before it is sent, and the global stop proof is withdrawn
// with it: from then on the container may run. An attempt whose answer was
// lost is continued, not counted again; a start that happened and stopped
// again used its attempt.
func (c *Controller) recoveryStartWorkspace(record Record) error {
	rec := record.Lifecycle.Recovery
	retained := c.sandbox.(appRuntime.RetainedRuntime)
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	defer cancel()
	workspace, err := retained.InspectRetainedWorkspace(ctx, retainedIdentity(record))
	if err != nil {
		return c.stopOrRetry(record, err, false)
	}
	if rec.Start == nil || rec.Start.Used {
		if rec.Starts >= recoveryMaxStarts {
			return c.recoveryStop(record, RecoveryStartFailed, fmt.Sprintf("the sandbox did not keep running after %d starts; automatic recovery stopped", rec.Starts))
		}
		if workspace.Sandbox.Running {
			return c.recoveryStop(record, RecoveryRestartedInPlace, "the sandbox container runs again without this recovery having started it; automatic recovery cannot prove that its previous processes ended")
		}
		now := c.now().UTC()
		return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
			rec.Starts++
			rec.Start = &RecoveryStart{Attempt: rec.Starts, IntentAt: now, StartedBefore: workspace.StartedAt}
			if rec.PreviousStoppedAt == nil {
				rec.PreviousStoppedAt = cloneTime(l.RuntimeStoppedAt)
			}
			if rec.PreviousIncarnation == "" {
				rec.PreviousIncarnation = record.RuntimeIncarnation
			}
			l.RuntimeStoppedAt = nil
		})
	}
	if workspace.StartedAt != rec.Start.StartedBefore {
		// This attempt's start happened.
		if !workspace.Sandbox.Running {
			return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) { rec.Start.Used = true })
		}
		if !appRuntime.RetainedVolumesMatch(rec.Volumes, workspace.Volumes, "workspace") {
			return c.recoveryStop(record, RecoveryVolumeMismatch, "a volume of the sandbox changed when it started; automatic recovery stopped")
		}
		return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) { rec.Stage = recoveryVerifyRuntime })
	}
	if workspace.Sandbox.Running {
		return c.recoveryStop(record, RecoveryRestartedInPlace, "the sandbox container runs without this recovery's start; automatic recovery cannot prove that its previous processes ended")
	}
	if _, err := retained.StartRetainedWorkspace(ctx, retainedIdentity(record), rec.Volumes); err != nil {
		return c.stopOrRetry(record, err, false)
	}
	// The next pass observes the start (its Docker start time) and goes on.
	c.Notify(record.ID)
	return nil
}

// recoveryVerifyRuntime adopts the runtime the start produced after a full
// check of its owner, contract and process profile. Only here is the agent
// opened without a pinned incarnation.
func (c *Controller) recoveryVerifyRuntime(record Record) error {
	retained := c.sandbox.(appRuntime.RetainedRuntime)
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.recoveryStop(record, RecoveryProfileChanged, "the sandbox runtime agent is unavailable; automatic recovery stopped")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()
	workspace, err := retained.InspectRetainedWorkspace(ctx, retainedIdentity(record))
	if err != nil {
		return c.stopOrRetry(record, err, false)
	}
	if !workspace.Sandbox.Running {
		return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) {
			rec.Start.Used, rec.Stage = true, recoveryStartWorkspace
		})
	}
	bridge, err := agent.OpenAgent(ctx, retainedIdentity(record))
	if err != nil {
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(err, &incompatible) {
			record.Lifecycle.Recovery = nil
			return c.retainIncompatible(record, *incompatible)
		}
		if errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
			return c.recoveryStop(record, RecoveryIdentityMismatch, "the started sandbox runtime does not belong to this sandbox; automatic recovery stopped")
		}
		return c.recoveryRetry(record, err)
	}
	identity := bridge.Identity()
	if err := bridge.Close(); err != nil {
		return c.recoveryRetry(record, err)
	}
	if identity.Incarnation == "" || identity.ProcessProfile == nil || record.RuntimeProfile == nil ||
		identity.ProcessProfile.ID != record.RuntimeProfile.ID || identity.ProcessProfile.Digest != record.RuntimeProfile.Digest {
		return c.recoveryStop(record, RecoveryProfileChanged, "the started sandbox runtime has another process profile; automatic recovery stopped")
	}
	reachable := true
	deadline := minTime(c.now().UTC().Add(recoveryContextWindow), record.Lifecycle.Recovery.Deadline)
	return c.saveRecovery(record, LifecyclePatch{RuntimeProtocol: &identity.Protocol, RuntimeContract: &identity.Contract, RuntimeIncarnation: &identity.Incarnation, RuntimeReachable: &reachable},
		func(l *Lifecycle, rec *RecoveryLifecycle) {
			// Every later controller call addresses this incarnation. The
			// preparation's fingerprint stays the receipt of the original
			// preparation; it is not recomputed for this incarnation.
			if l.Provision.Spec.Preparation.TargetIncarnation != "" {
				l.Provision.Spec.Preparation.TargetIncarnation = identity.Incarnation
			}
			rec.Stage, rec.ContextDeadline, rec.ContextRevision = recoveryPublishContext, &deadline, 0
		})
}

// recoveryPublishContext republishes the environment context of a completed
// preparation to the new runtime incarnation. The preparation's result,
// deadline, finish time and fingerprint stay; nothing is prepared again.
func (c *Controller) recoveryPublishContext(record Record) error {
	rec := record.Lifecycle.Recovery
	p := record.Lifecycle.ProjectPreparation
	if p == nil || !p.Complete() {
		// A preparation that failed or was still running stays as it is; the
		// ordinary controller settles it once the sandbox is ready.
		return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) { rec.Stage = recoveryOutputGrant })
	}
	if rec.ContextDeadline != nil && !c.now().UTC().Before(*rec.ContextDeadline) {
		return c.recoveryStop(record, RecoveryDeadlineExceeded, "the sandbox environment context was not published to the recovered runtime in time; automatic recovery stopped")
	}
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.recoveryRetry(record, errors.New("sandbox runtime agent is unavailable"))
	}
	ctx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
	defer cancel()
	sandbox := workspaceIdentity(record)
	if rec.ContextRevision == 0 || p.ContextRevision != rec.ContextRevision {
		identity, err := appRuntime.ProcessIdentity(ctx, agent, sandbox)
		if err != nil {
			return c.recoveryRetry(record, err)
		}
		value := p.Clone()
		value.ContextRevision++
		value.ContextConfirmed, value.APIRefreshRevision = false, 0
		dto := projectContext(record, value, identity.InstallationID)
		if dto.APIConnections, err = c.apiContext(ctx, record); err != nil {
			return c.recoveryRetry(record, err)
		}
		payload, err := json.Marshal(dto)
		if err != nil {
			return c.recoveryRetry(record, err)
		}
		value.ContextPayload = payload
		return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
			l.ProjectPreparation = &value
			rec.ContextRevision = value.ContextRevision
		})
	}
	guide := p.EnvironmentGuide
	if !p.ContextConfirmed {
		var dto appRuntime.EnvironmentContext
		if err := json.Unmarshal(p.ContextPayload, &dto); err != nil {
			return c.recoveryRetry(record, err)
		}
		var err error
		if guide, err = appRuntime.MaterializeEnvironmentContext(ctx, agent, sandbox, dto); err != nil {
			return c.recoveryRetry(record, err)
		}
	}
	return c.saveRecovery(record, LifecyclePatch{}, func(l *Lifecycle, rec *RecoveryLifecycle) {
		value := l.ProjectPreparation.Clone()
		value.ContextConfirmed, value.EnvironmentGuide = true, guide
		l.ProjectPreparation = &value
		rec.Stage = recoveryOutputGrant
	})
}

// recoveryOutputGrant binds the sandbox's output grant to the new
// incarnation before any work can be admitted.
func (c *Controller) recoveryOutputGrant(record Record) error {
	if grants := c.outputGrantRecovery(); grants != nil {
		ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
		err := grants.RecoverOutputGrant(ctx, record)
		cancel()
		var required *RecoveryRequiredError
		if errors.As(err, &required) {
			return c.recoveryStop(record, required.Reason, required.Message)
		}
		if errors.Is(err, ErrOutputStorageUnavailable) {
			// Named in retry_reason, and in the verdict if time runs out.
			return c.recoveryRetry(record, &appRuntime.ProvisioningFault{Reason: recoveryRetryOutputStorage, Cause: err})
		}
		if err != nil {
			return c.recoveryRetry(record, fmt.Errorf("recover output grant: %w", err))
		}
	}
	return c.saveRecovery(record, LifecyclePatch{}, func(_ *Lifecycle, rec *RecoveryLifecycle) { rec.Stage = recoveryResources })
}

// recoveryFinish recovers the resources of the new incarnation, then opens
// admission with one commit: ready, reachable and resources recovered by
// this Manager generation.
func (c *Controller) recoveryFinish(record Record) error {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if err := c.recoverResources(ctx, record); err != nil {
		return c.recoveryRetry(record, err)
	}
	status, failure, cleanup := StateReady, "", false
	now := c.now().UTC()
	l := record.Lifecycle.Clone()
	l.Provision.Step = StepComplete
	l.RuntimeStoppedAt = nil
	l.ResourcesRecoveredGeneration = c.generation
	rec := l.Recovery
	*rec = RecoveryLifecycle{State: RecoveryCompleted, Trigger: rec.Trigger, Generation: rec.Generation, StartedAt: rec.StartedAt, Deadline: rec.Deadline, Starts: rec.Starts,
		PreviousIncarnation: rec.PreviousIncarnation, PreviousStoppedAt: rec.PreviousStoppedAt, CompletedAt: &now}
	updated, applied, err := c.commit(record, "", LifecyclePatch{Status: &status, Failure: &failure, CleanupPending: &cleanup, Lifecycle: immediate(l, c.now)})
	if err == nil && applied {
		c.Notify(updated.ID)
		c.audit(LifecycleObservation{Action: "sandbox_recovered", SessionID: record.ID, Outcome: "ready", Attempt: rec.Starts, MaxAttempts: recoveryMaxStarts})
	}
	return err
}

// recoveryStop ends automatic recovery with reason. A workspace this
// recovery may have started is stopped again first (stopAfterRequired).
func (c *Controller) recoveryStop(record Record, reason, message string) error {
	status, reachable := StateFailed, false
	now := c.now().UTC()
	l := record.Lifecycle.Clone()
	rec := l.Recovery
	requiredRecovery(rec, reason, message, now)
	rec.StopPending = rec.Start != nil && reason != RecoveryRestartedInPlace && reason != RecoveryContainerMissing
	l.Retry = RetryState{}
	l.NextAttemptAt = nil
	if rec.StopPending {
		l.NextAttemptAt = &now
	}
	_, applied, err := c.commit(record, "", LifecyclePatch{Status: &status, Failure: &message, RuntimeReachable: &reachable, Lifecycle: l})
	if err == nil && applied {
		c.audit(LifecycleObservation{Action: "sandbox_recovery_required", SessionID: record.ID, Reason: reason, Outcome: "required", Attempt: rec.Starts, MaxAttempts: recoveryMaxStarts})
		if rec.StopPending {
			c.Notify(record.ID)
		}
	}
	return err
}

// stopAfterRequired stops the workspace a stopped recovery may have started
// and restores the stop proof. A container whose ownership cannot be
// verified is left as it is.
func (c *Controller) stopAfterRequired(record Record) error {
	stopper, ok := c.sandbox.(appRuntime.RetentionRuntime)
	if !ok {
		return c.waitRecovery(record, 0, func(l *Lifecycle, rec *RecoveryLifecycle) { rec.StopPending = false; l.NextAttemptAt = nil })
	}
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	actual, err := stopper.Stop(ctx, retainedIdentity(record))
	cancel()
	switch {
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing):
		now := c.now().UTC()
		return c.commitRequiredStop(record, &now)
	case errors.Is(err, appRuntime.ErrSandboxIdentityMismatch):
		return c.commitRequiredStop(record, nil)
	case err != nil:
		return c.retry(record, "", StepObserveReady, err)
	case actual.Running:
		return c.retry(record, "", StepObserveReady, appRuntime.ErrTerminationUnconfirmed)
	}
	now := c.now().UTC()
	return c.commitRequiredStop(record, &now)
}

func (c *Controller) commitRequiredStop(record Record, stoppedAt *time.Time) error {
	l := record.Lifecycle.Clone()
	l.Recovery.StopPending = false
	l.RuntimeStoppedAt = stoppedAt
	l.NextAttemptAt = nil
	l.Retry = RetryState{}
	if stoppedAt != nil {
		// One more step follows under the restored stop proof: it settles
		// the owners of the stopped runtime (settleRequired) and leaves the
		// sandbox unscheduled, or, for a verdict an earlier Manager reached
		// with start_failed or recovery_deadline_exceeded, begins this
		// Manager's one more bounded cycle (rearmRecovery).
		return c.commitAndNotify(record, "", LifecyclePatch{Lifecycle: immediate(l, c.now)})
	}
	_, _, err := c.commit(record, "", LifecyclePatch{Lifecycle: l})
	return err
}
