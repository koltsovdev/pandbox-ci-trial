package session

import (
	"context"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"time"
)

func (c *Controller) provisionContext(record Record, limit time.Duration) (context.Context, context.CancelFunc) {
	remaining := record.Lifecycle.Provision.Deadline.Sub(c.now().UTC())
	if remaining < limit {
		limit = remaining
	}
	ctx, cancel := context.WithTimeout(c.ctx, limit)
	ctx = appRuntime.WithProvisioningMetadata(ctx, appRuntime.ProvisioningMetadata{SessionID: record.ID, OperationID: record.Lifecycle.Provision.OperationID, Step: string(record.Lifecycle.Provision.Step), Generation: c.generation, Attempt: record.Lifecycle.Provision.DispatchAttempts, Deadline: record.Lifecycle.Provision.Deadline, DispatchedAt: time.Now().UTC()})
	return ctx, cancel
}

// Failed provisioning uses the existing resource cleaner and durable lifecycle
// scan. Empty workspace identity does not discharge service resource debt.
func (c *Controller) cleanupFailed(record Record) error {
	lifecycle := record.Lifecycle.Clone()
	if lifecycle.Delete == nil {
		lifecycle.Delete = &DeleteLifecycle{OperationID: lifecycle.Provision.OperationID, Force: true, Step: StepDeleteResources}
	}
	// This transient snapshot uses exactly the delete resource order; its CAS
	// persists the cleanup cursor, never a new operation or changed bindings.
	record.Lifecycle = lifecycle
	if lifecycle.Delete.Step != StepConfirmDeleted {
		return c.deleteResources(record)
	}
	// Older cursors already prove resource removal but may lack the stop
	// timestamp and still advertise a reachable guest.
	if lifecycle.RuntimeStoppedAt == nil || record.RuntimeReachable {
		if lifecycle.RuntimeStoppedAt == nil {
			now := c.now().UTC()
			lifecycle.RuntimeStoppedAt = &now
		}
		reachable := false
		return c.commitAndNotify(record, lifecycle.Delete.OperationID, LifecyclePatch{RuntimeReachable: &reachable, Lifecycle: immediate(lifecycle, c.now)})
	}
	recoveryCtx, recoveryCancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer recoveryCancel()
	if err := c.recoverResources(recoveryCtx, record); err != nil {
		return c.retry(record, lifecycle.Provision.OperationID, StepConfirmDeleted, err)
	}
	if !lifecycle.Delete.RequestedAt.IsZero() {
		return c.confirmDeleted(record)
	}
	lifecycle.Delete = nil
	lifecycle.Provision.CleanupBlockedReason = ""
	lifecycle.NextAttemptAt = nil
	lifecycle.Retry = RetryState{}
	cleanup := false
	_, _, err := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{CleanupPending: &cleanup, Lifecycle: lifecycle})
	return err
}

func allocationUnavailable(runtime any) error {
	if readiness, ok := runtime.(appRuntime.CapabilityReadiness); ok {
		return readiness.CheckAllocation()
	}
	return nil
}

// An uncertain dispatch is observed under its original identity. A negative
// read does not authorize a second Create: the previous daemon request may
// still commit. The accepted deadline bounds waiting, and cleanup retains debt.
func (c *Controller) resolveUncertainResource(record Record) error {
	p := record.Lifecycle.Provision
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	var observed appRuntime.ProvisioningResult
	var err error
	index := nextService(p.Spec)
	if p.UncertainStep == StepEnsureWorkspace {
		observed, err = c.runtime.ObserveWorkspace(ctx, workspaceIdentity(record), operationIdentity(record, appRuntime.RoleWorkspace, ""))
	} else {
		services, e := c.serviceRuntime()
		if e != nil {
			return c.fail(record, p.OperationID, "Service runtime unavailable")
		}
		spec := appRuntime.ServiceResourceSpec{SessionID: record.ID, OperationID: p.OperationID, SpecFingerprint: p.Spec.Fingerprint}
		kind := "network"
		if p.UncertainStep != StepEnsureServiceNetwork {
			spec, err = frozenServiceSpec(record, index)
			if err != nil {
				return c.fail(record, p.OperationID, "Frozen service identity unavailable")
			}
			kind = "volume"
			if p.UncertainStep == StepEnsureServiceContainer {
				kind = "container"
			}
		}
		observed, err = services.ObserveServiceResource(ctx, spec, kind)
	}
	if err != nil {
		return c.retry(record, p.OperationID, p.Step, &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: appRuntime.ProvisioningReason(err), Cause: err})
	}
	if observed.Outcome == appRuntime.OutcomeIdentityConflict || observed.Outcome == appRuntime.OutcomePermanentFailure {
		return c.fail(record, p.OperationID, "Resource identity conflict")
	}
	lifecycle := record.Lifecycle.Clone()
	if observed.Outcome != appRuntime.OutcomeConfirmed {
		next := minTime(c.now().UTC().Add(2*time.Second), p.Deadline)
		lifecycle.NextAttemptAt = &next
		_, _, err = c.commit(record, p.OperationID, LifecyclePatch{Lifecycle: lifecycle})
		return err
	}
	lifecycle.Provision.UncertainStep = ""
	patch := LifecyclePatch{Lifecycle: lifecycle}
	switch p.UncertainStep {
	case StepEnsureWorkspace:
		patch.Lifecycle.Provision.WorkspaceCreated = true
		patch.Lifecycle.Provision.Step = StepWorkspaceRecorded
		id := observed.Sandbox.ContainerID
		patch.ContainerID = &id
	case StepEnsureServiceNetwork:
		patch.Lifecycle.Provision.ServiceNetworkConfirmed = true
		patch.Lifecycle.Provision.Step = StepEnsureServiceImage
	case StepEnsureServiceVolume:
		patch.Lifecycle.Provision.Spec.ServiceSteps[index].VolumeConfirmed = true
		patch.Lifecycle.Provision.Step = StepEnsureServiceContainer
	case StepEnsureServiceContainer:
		patch.Lifecycle.Provision.Spec.ServiceSteps[index].ContainerID = observed.Sandbox.ContainerID
		patch.Lifecycle.Provision.Step = StepObserveService
	}
	patch.Lifecycle = immediate(patch.Lifecycle, c.now)
	return c.commitAndNotify(record, p.OperationID, patch)
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (c *Controller) settleCleanupUncertainty(record Record) (Record, bool, error) {
	p := record.Lifecycle.Provision
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	var observed appRuntime.ProvisioningResult
	var err error
	if p.UncertainStep == StepEnsureWorkspace {
		observed, err = c.runtime.ObserveWorkspace(ctx, workspaceIdentity(record), operationIdentity(record, appRuntime.RoleWorkspace, ""))
	} else {
		services, e := c.serviceRuntime()
		if e != nil {
			return Record{}, false, e
		}
		spec := appRuntime.ServiceResourceSpec{SessionID: record.ID, OperationID: p.OperationID, SpecFingerprint: p.Spec.Fingerprint}
		kind := "network"
		if p.UncertainStep != StepEnsureServiceNetwork {
			spec, err = frozenServiceSpec(record, nextService(p.Spec))
			if err != nil {
				return Record{}, false, err
			}
			kind = "volume"
			if p.UncertainStep == StepEnsureServiceContainer {
				kind = "container"
			}
		}
		observed, err = services.ObserveServiceResource(ctx, spec, kind)
	}
	lifecycle := record.Lifecycle.Clone()
	op := lifecycle.Delete.OperationID
	if err != nil {
		return Record{}, false, c.retry(record, op, StepDeleteResources, err)
	}
	if observed.Outcome != appRuntime.OutcomeConfirmed {
		lifecycle.Provision.CleanupBlockedReason = "outcome_unknown"
		if observed.Outcome == appRuntime.OutcomeIdentityConflict {
			lifecycle.Provision.CleanupBlockedReason = "identity_conflict"
		}
		next := c.now().UTC().Add(time.Minute)
		lifecycle.NextAttemptAt = &next
		cleanup := true
		_, _, err = c.commit(record, op, LifecyclePatch{Lifecycle: lifecycle, CleanupPending: &cleanup})
		return Record{}, false, err
	}
	lifecycle.Provision.UncertainStep = ""
	lifecycle.Provision.CleanupBlockedReason = ""
	patch := LifecyclePatch{Lifecycle: lifecycle}
	if p.UncertainStep == StepEnsureWorkspace {
		id := observed.Sandbox.ContainerID
		patch.ContainerID = &id
	}
	return c.commit(record, op, patch)
}
