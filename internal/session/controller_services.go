package session

import (
	"context"
	"errors"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (c *Controller) serviceRuntime() (appRuntime.ServiceResourceRuntime, error) {
	services, ok := c.runtime.(appRuntime.ServiceResourceRuntime)
	if !ok {
		return nil, errors.New("service resource runtime is unavailable")
	}
	return services, nil
}

func (c *Controller) retryMutation(record Record, step LifecycleStep, result appRuntime.ProvisioningResult, err error) error {
	cause := provisioningOutcomeError(result, err)
	if result.Outcome == appRuntime.OutcomeNotDispatched || result.Outcome == appRuntime.OutcomeRejected {
		lifecycle := record.Lifecycle.Clone()
		if lifecycle.Provision.Step == step && lifecycle.Provision.UncertainStep == step {
			lifecycle.Provision.UncertainStep = ""
			record.Lifecycle = lifecycle
		}
	}
	return c.retry(record, record.Lifecycle.Provision.OperationID, step, cause)
}

// nextService is the first service still to start. A service that failed to
// start is settled without being Ready: the sandbox goes on without it.
func nextService(spec FrozenProvisionSpec) int {
	for index := range spec.ServiceSteps {
		if step := spec.ServiceSteps[index]; !step.Ready && !failedAtStart(step) {
			return index
		}
	}
	return -1
}

func frozenServiceSpec(record Record, index int) (appRuntime.ServiceResourceSpec, error) {
	spec := record.Lifecycle.Provision.Spec
	if spec.Environment == nil || index < 0 || index >= len(spec.ServiceSteps) {
		return appRuntime.ServiceResourceSpec{}, errors.New("frozen service is missing")
	}
	id := spec.ServiceSteps[index].ID
	for _, manifest := range spec.Environment.Services {
		if manifest.ID == id {
			return appRuntime.ServiceResourceSpec{SessionID: record.ID, OperationID: record.Lifecycle.Provision.OperationID, SpecFingerprint: spec.Fingerprint, Manifest: manifest}, nil
		}
	}
	return appRuntime.ServiceResourceSpec{}, errors.New("frozen service manifest is missing")
}

func (c *Controller) ensureServiceNetwork(record Record) error {
	services, err := c.serviceRuntime()
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	observed, ensureErr := services.EnsureServiceNetwork(ctx, record.ID, record.Lifecycle.Provision.OperationID, record.Lifecycle.Provision.Spec.Fingerprint)
	if err := provisioningOutcomeError(observed, ensureErr); err != nil {
		return c.retryMutation(record, StepEnsureServiceNetwork, observed, ensureErr)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.ServiceNetworkConfirmed = true
	lifecycle.Provision.UncertainStep = ""
	lifecycle.Provision.Step = StepEnsureServiceImage
	return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) ensureServiceImage(record Record) error {
	index := nextService(record.Lifecycle.Provision.Spec)
	if index < 0 {
		lifecycle := record.Lifecycle.Clone()
		lifecycle.Provision.Step = workspaceEnsureStep(lifecycle.Provision.Spec)
		return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	}
	manifest, err := frozenServiceSpec(record, index)
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	materializer, ok := c.sandbox.(appRuntime.ImageMaterializer)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "service image materializer is unavailable")
	}
	ctx, cancel := c.provisionContext(record, min(2*time.Minute, serviceStartDeadline(record.Lifecycle.Provision).Sub(c.now().UTC())))
	_, err = materializer.EnsureImage(ctx, manifest.Manifest.Image, record.Lifecycle.Provision.Spec.Environment.Platform)
	cancel()
	if err != nil {
		return c.serviceStepFailed(record, index, StepEnsureServiceImage, err, func() (ServiceStartFailure, *ServiceObservation) {
			return c.imageStartFailure(record, index, err)
		})
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec.ServiceSteps[index].ImageMaterialized = true
	lifecycle.Provision.Step = StepEnsureServiceVolume
	return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) ensureServiceVolume(record Record) error {
	index := nextService(record.Lifecycle.Provision.Spec)
	manifest, err := frozenServiceSpec(record, index)
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	services, err := c.serviceRuntime()
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	observed, ensureErr := services.EnsureServiceVolume(ctx, manifest)
	if err := provisioningOutcomeError(observed, ensureErr); err != nil {
		if handled, settleErr := c.refusedServiceResource(record, index, StepEnsureServiceVolume, observed, err, "service_volume_unavailable", ": its volume could not be prepared; no start was attempted"); handled {
			return settleErr
		}
		return c.retryMutation(record, StepEnsureServiceVolume, observed, ensureErr)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec.ServiceSteps[index].VolumeConfirmed = true
	lifecycle.Provision.UncertainStep = ""
	lifecycle.Provision.Step = StepEnsureServiceContainer
	return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) ensureServiceContainer(record Record) error {
	index := nextService(record.Lifecycle.Provision.Spec)
	manifest, err := frozenServiceSpec(record, index)
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	services, err := c.serviceRuntime()
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	observed, ensureErr := services.EnsureServiceContainer(ctx, manifest)
	providerErr := ensureErr
	id := observed.Sandbox.ContainerID
	ensureErr = provisioningOutcomeError(observed, ensureErr)
	if ensureErr != nil {
		if handled, settleErr := c.refusedServiceResource(record, index, StepEnsureServiceContainer, observed, ensureErr, "service_container_unavailable", ": its container was refused; no start was attempted"); handled {
			return settleErr
		}
		if id != "" && record.Lifecycle.Provision.Spec.ServiceSteps[index].ContainerID == "" {
			lifecycle := record.Lifecycle.Clone()
			lifecycle.Provision.Spec.ServiceSteps[index].ContainerID = id
			updated, applied, err := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
			if err != nil || !applied {
				return err
			}
			record = updated
		}
		return c.retryMutation(record, StepEnsureServiceContainer, observed, providerErr)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec.ServiceSteps[index].ContainerID = id
	lifecycle.Provision.UncertainStep = ""
	lifecycle.Provision.Step = StepObserveService
	return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

func (c *Controller) observeService(record Record) error {
	index := nextService(record.Lifecycle.Provision.Spec)
	manifest, err := frozenServiceSpec(record, index)
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	services, err := c.serviceRuntime()
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	var ready appRuntime.ProvisioningResult
	var observeErr error
	if starter, ok := services.(appRuntime.ServiceStartObserver); ok {
		// First start: a process that exited is a confirmed outcome, not a
		// reason to start it again until the readiness bound.
		var started appRuntime.ServiceStart
		started, observeErr = starter.ObserveServiceStart(ctx, manifest)
		ready = appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending, ObservedAt: started.ObservedAt}
		if started.Ready {
			ready.Outcome = appRuntime.OutcomeConfirmed
		}
		cancel()
		if observeErr == nil && started.Exited {
			return c.serviceExited(record, index, started.ExitCode)
		}
	} else {
		ready, observeErr = services.ObserveServiceReady(ctx, manifest)
		cancel()
		if ready.Outcome != appRuntime.OutcomePending {
			observeErr = provisioningOutcomeError(ready, observeErr)
		}
	}
	if observeErr != nil {
		return c.serviceStepFailed(record, index, StepObserveService, observeErr, func() (ServiceStartFailure, *ServiceObservation) {
			return c.observationStartFailure(record, index)
		})
	}
	lifecycle := record.Lifecycle.Clone()
	if ready.Outcome != appRuntime.OutcomeConfirmed {
		// Successful health polling refunds its pre-dispatch reservation. A lost
		// acknowledgement retains it, so restart cannot erase possible failures.
		if lifecycle.Provision.DispatchAttempts > 0 {
			lifecycle.Provision.DispatchAttempts--
		}
		next := c.now().UTC().Add(2 * time.Second)
		lifecycle.NextAttemptAt = &next
		_, _, err := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
		return err
	}
	started := c.now().UTC()
	lifecycle.Provision.Spec.ServiceSteps[index].Ready = true
	lifecycle.Provision.Spec.ServiceSteps[index].StartedAt = &started
	lifecycle.Provision.Spec.ServiceSteps[index].Health = "ready"
	lifecycle.Provision.Spec.ServiceSteps[index].ObservedAt = ready.ObservedAt
	lifecycle.Provision.Spec.ServiceSteps[index].HealthFailures = 0
	lifecycle.Provision.Step = StepEnsureServiceImage
	if nextService(lifecycle.Provision.Spec) < 0 {
		lifecycle.Provision.Step = workspaceEnsureStep(lifecycle.Provision.Spec)
	}
	return c.commitAndNotify(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
}

// serviceProbeInterval spaces the readiness commands of a healthy service.
// Each one starts a client such as mongosh, which costs up to a CPU-second.
const serviceProbeInterval = time.Minute

// A Ready workspace keeps its Terminal and process grants while the existing
// controller observes its sidecar services. Every observation starts a
// stopped service again. A healthy one runs its readiness command once per
// serviceProbeInterval, measured from its last confirmation; a recovering one
// runs it every time. Three unsuccessful observations bound automatic
// recovery; an explicit retry clears the durable failure count.
func (c *Controller) observeServiceHealth(record Record, lifecycle *Lifecycle) {
	if record.Environment == nil || len(lifecycle.Provision.Spec.ServiceSteps) == 0 {
		return
	}
	services, err := c.serviceRuntime()
	if err != nil {
		c.logger.Error("observe service health", "session_id", record.ID, "error", err)
		return
	}
	for index := range lifecycle.Provision.Spec.ServiceSteps {
		step := &lifecycle.Provision.Spec.ServiceSteps[index]
		if !step.Ready || step.Health == "degraded" {
			continue
		}
		spec, specErr := frozenServiceSpec(record, index)
		if specErr != nil {
			step.HealthFailures = 3
			step.Health = "degraded"
			continue
		}
		observe := services.ObserveServiceReady
		running, between := services.(appRuntime.ServiceRunningObserver)
		between = between && step.Health == "ready" && !step.ObservedAt.IsZero()
		if between {
			// A confirmation stamped ahead of the clock (the wall clock stepped
			// back) is due now, not when the clock catches up with it.
			elapsed := c.now().Sub(step.ObservedAt)
			between = elapsed >= 0 && elapsed < serviceProbeInterval
		}
		if between {
			observe = running.ObserveServiceRunning
		}
		probeCtx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		ready, probeErr := observe(probeCtx, spec)
		cancel()
		if probeErr != nil {
			c.logger.Warn("service health probe failed", "session_id", record.ID, "service_id", step.ID, "error", probeErr)
		}
		if ready.Outcome == appRuntime.OutcomeConfirmed && probeErr == nil {
			if between {
				// A running service keeps its last confirmation.
				continue
			}
			step.Health = "ready"
			step.ObservedAt = ready.ObservedAt
			step.HealthFailures = 0
			continue
		}
		step.HealthFailures++
		step.Health = "recovering"
		if step.HealthFailures >= 3 {
			step.Health = "degraded"
		}
	}
}

func (c *Controller) deleteServiceResources(record Record) (bool, error) {
	services, err := c.serviceRuntime()
	if err != nil {
		return false, c.retry(record, record.Lifecycle.Delete.OperationID, StepDeleteResources, err)
	}
	lifecycle := record.Lifecycle.Clone()
	phase := lifecycle.Delete.ServiceCleanupPhase
	if phase == "" {
		phase = "containers"
	}
	index := lifecycle.Delete.ServiceCleanupIndex
	count := len(lifecycle.Provision.Spec.ServiceSteps)
	if (phase == "containers" || phase == "volumes") && index < count {
		manifest, err := frozenServiceSpec(record, index)
		if err != nil {
			return false, c.failDelete(record, err.Error(), operationFailure("delete_service_spec", time.Now(), err))
		}
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		if phase == "containers" {
			err = services.DeleteServiceContainer(ctx, manifest)
		} else {
			err = services.DeleteServiceVolume(ctx, manifest)
		}
		cancel()
		if err != nil {
			return false, c.retry(record, lifecycle.Delete.OperationID, StepDeleteResources, err)
		}
		lifecycle.Delete.ServiceCleanupPhase = phase
		lifecycle.Delete.ServiceCleanupIndex = index + 1
		return false, c.commitAndNotify(record, lifecycle.Delete.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	}
	if phase == "containers" || phase == "volumes" {
		if phase == "containers" {
			lifecycle.Delete.ServiceCleanupPhase = "volumes"
		} else {
			lifecycle.Delete.ServiceCleanupPhase = "network"
		}
		lifecycle.Delete.ServiceCleanupIndex = 0
		return false, c.commitAndNotify(record, lifecycle.Delete.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	}
	if phase == "network" {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err := services.DeleteServiceNetwork(ctx, record.ID, record.Lifecycle.Provision.OperationID, record.Lifecycle.Provision.Spec.Fingerprint)
		cancel()
		if err != nil {
			return false, c.retry(record, lifecycle.Delete.OperationID, StepDeleteResources, err)
		}
		lifecycle.Delete.ServiceCleanupPhase = "done"
		return false, c.commitAndNotify(record, lifecycle.Delete.OperationID, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	}
	return phase == "done", nil
}

func (c *Controller) cleanupTombstoneServices(record Record) error {
	services, err := c.serviceRuntime()
	if err != nil {
		return err
	}
	for index := range record.Lifecycle.Provision.Spec.ServiceSteps {
		manifest, err := frozenServiceSpec(record, index)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err = services.DeleteServiceContainer(ctx, manifest)
		cancel()
		if err != nil {
			return err
		}
		ctx, cancel = context.WithTimeout(c.ctx, 10*time.Second)
		err = services.DeleteServiceVolume(ctx, manifest)
		cancel()
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return services.DeleteServiceNetwork(ctx, record.ID, record.Lifecycle.Provision.OperationID, record.Lifecycle.Provision.Spec.Fingerprint)
}

// Outcome certainty is independent of the presence of an SDK error.
func provisioningOutcomeError(result appRuntime.ProvisioningResult, err error) error {
	if result.Outcome == appRuntime.OutcomeConfirmed {
		return err
	}
	reason := result.Reason
	if reason == "" {
		reason = "dependency_unavailable"
	}
	if result.Outcome == appRuntime.OutcomeIdentityConflict {
		reason = "identity_conflict"
	}
	if result.Outcome == appRuntime.OutcomePermanentFailure && reason == "dependency_unavailable" {
		reason = "invalid_runtime_spec"
	}
	var fault *appRuntime.ProvisioningFault
	if err != nil {
		if errors.As(err, &fault) {
			return err
		}
		if result.Outcome != appRuntime.OutcomeNotDispatched && result.Outcome != appRuntime.OutcomeRejected {
			return err
		}
	}
	return &appRuntime.ProvisioningFault{Outcome: result.Outcome, Reason: reason, Cause: err}
}
