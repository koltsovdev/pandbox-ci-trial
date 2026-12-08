package session

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (c *Controller) detectIncompatibility(record Record) (bool, error) {
	ctx, cancel := context.WithTimeout(diagnostics.WithFailureObserver(c.ctx), 10*time.Second)
	defer cancel()
	actual, err := c.sandbox.Inspect(ctx, record.ContainerID)
	if err != nil {
		// Failed cleanup must not destroy an incompletely observed existing workspace.
		if !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			return true, c.retry(record, "", StepObserveReady, err)
		}
		return false, nil
	}
	if !matchesDurableWorkspace(record, actual) {
		return true, c.retry(record, "", StepObserveReady, appRuntime.ErrSandboxIdentityMismatch)
	}
	if rejected := appRuntime.RuntimeCompatibility(actual.RuntimeProtocol, actual.RuntimeContract); rejected != nil {
		return true, c.retainIncompatible(record, *rejected)
	}
	return false, nil
}
func (c *Controller) retainIncompatible(record Record, reason appRuntime.RuntimeIncompatibility) error {
	l := record.Lifecycle.Clone()
	now := c.now().UTC()
	if l.Incompatibility == nil {
		l.Incompatibility = &IncompatibilityLifecycle{Runtime: reason, DetectedAt: now, Step: StepStopWorkspace}
	}
	// Drop only the automatic provisioning cleaner. Explicit user intent is
	// protected by revision CAS and takes priority at the next queue turn.
	if l.Delete != nil && l.Delete.OperationID == l.Provision.OperationID {
		l.Delete = nil
	}
	l.NextAttemptAt = &now
	l.Retry = RetryState{}
	status := StateIncompatible
	reachable, cleanup := false, false
	failure := ""
	return c.commitAndNotify(record, "", LifecyclePatch{Status: &status, RuntimeReachable: &reachable, CleanupPending: &cleanup, Failure: &failure, Lifecycle: l})
}
func (c *Controller) advanceIncompatibility(record Record) error {
	l := record.Lifecycle.Clone()
	in := l.Incompatibility
	if in == nil {
		return errors.New("incompatible workspace has no durable stop intent")
	}
	if in.StoppedAt != nil && in.Step == StepComplete {
		if l.ResourcesRecoveredGeneration == c.generation {
			return nil
		}
		// Recheck retained resources once on manager startup, without guest RPC or Start.
		in.Step = StepStopWorkspace
		in.WorkspaceStoppedAt = nil
		in.StoppedAt = nil
		in.ServiceIndex = 0
		return c.continueNow(record, "", l)
	}
	switch in.Step {
	case StepStopWorkspace:
		stopper, ok := c.sandbox.(appRuntime.RetentionRuntime)
		if !ok {
			return c.retry(record, "", in.Step, errors.New("docker retention unavailable"))
		}
		ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
		actual, err := stopper.Stop(ctx, workspaceIdentity(record))
		cancel()
		if err == nil && (actual.Running || actual.ContainerID != record.ContainerID || !matchesDurableWorkspace(record, actual)) {
			err = appRuntime.ErrTerminationUnconfirmed
		}
		if err != nil {
			return c.retry(record, "", in.Step, err)
		}
		now := c.now().UTC()
		in.WorkspaceStoppedAt = &now
		in.Step = StepStopServices
	case StepStopServices:
		if in.ServiceIndex < len(l.Provision.Spec.ServiceSteps) {
			spec, err := frozenServiceSpec(record, in.ServiceIndex)
			if err != nil {
				return c.retry(record, "", in.Step, err)
			}
			spec.ContainerID = l.Provision.Spec.ServiceSteps[in.ServiceIndex].ContainerID
			stopper, ok := c.sandbox.(appRuntime.ServiceRetentionRuntime)
			if !ok {
				return c.retry(record, "", in.Step, errors.New("service retention unavailable"))
			}
			ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
			err = stopper.StopServiceContainer(ctx, spec)
			cancel()
			if err != nil {
				return c.retry(record, "", in.Step, err)
			}
			in.ServiceIndex++
		} else {
			now := c.now().UTC()
			in.StoppedAt = &now
			in.Step = StepRecoverStopped
		}
	case StepRecoverStopped:
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err := c.recoverResources(ctx, record)
		cancel()
		if err != nil {
			return c.retry(record, "", in.Step, err)
		}
		in.Step = StepComplete
		l.ResourcesRecoveredGeneration = c.generation
		l.NextAttemptAt = nil
		l.Retry = RetryState{}
		_, _, err = c.commit(record, "", LifecyclePatch{Lifecycle: l})
		return err
	default:
		return errors.New("invalid retention step")
	}
	return c.continueNow(record, "", l)
}
