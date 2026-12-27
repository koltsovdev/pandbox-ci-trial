package session

import (
	"errors"
	"fmt"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// A service the user added must not prevent the sandbox from starting. At
// first start a service whose image cannot be obtained, whose process exits,
// or which stays unready past its bound is marked failed for that service
// alone; provisioning goes on with the next service and the workspace.
const (
	// serviceStartReserve is the end of the ten-minute provisioning deadline
	// that service starts never use: it stays for the workspace and project.
	serviceStartReserve = 5 * time.Minute
	// serviceReadyBound is how long one started service may stay unready.
	serviceReadyBound = 2 * time.Minute
	// serviceStartAttempts bounds the tries of one service step.
	serviceStartAttempts = 3
)

// serviceStartDeadline bounds the sandbox's total waiting for optional
// services, so several pulls or readiness waits cannot use the time the
// workspace needs.
func serviceStartDeadline(provision ProvisionLifecycle) time.Time {
	return provision.Deadline.Add(-serviceStartReserve)
}

// failedAtStart is a service settled without ever becoming ready in this
// sandbox: degraded, or recovering while an explicit retry runs. Its typed
// StartFailure is optional detail: after a rollback the predecessor keeps
// these health fields but drops the detail.
func failedAtStart(step FrozenServiceStep) bool {
	return !step.Ready && (step.Health == "degraded" || step.Health == "recovering")
}

func serviceStartStep(step LifecycleStep) bool {
	switch step {
	case StepEnsureServiceImage, StepEnsureServiceVolume, StepEnsureServiceContainer, StepObserveService:
		return true
	}
	return false
}

// unsafeServiceFailure is a failure the workspace would share: the Engine
// refused the Manager, or a resource is not the one this sandbox created.
// It keeps failing the sandbox.
func unsafeServiceFailure(err error) bool {
	switch appRuntime.ProvisioningReason(err) {
	case "permission_denied", "identity_conflict", "engine_mismatch":
		return true
	}
	return false
}

// serviceStepFailed retries a transient failure of a service step while its
// attempts and the services' deadline allow. Past them, or for a permanent
// failure, the service alone is marked failed.
func (c *Controller) serviceStepFailed(record Record, index int, step LifecycleStep, err error, failure func() (ServiceStartFailure, *ServiceObservation)) error {
	lifecycle := record.Lifecycle
	attempts := 1
	if lifecycle.Retry.Step == step {
		attempts = lifecycle.Retry.Attempts + 1
	}
	if unsafeServiceFailure(err) || !appRuntime.PermanentProvisioningError(err) && attempts < serviceStartAttempts &&
		lifecycle.Provision.DispatchAttempts < serviceStartAttempts && c.now().UTC().Before(serviceStartDeadline(lifecycle.Provision)) {
		return c.retry(record, lifecycle.Provision.OperationID, step, err)
	}
	c.logger.Warn("service start failed", "session_id", record.ID, "step", step, "error", err)
	settled, observation := failure()
	return c.serviceStartFailed(record, index, settled, observation)
}

// refusedServiceResource handles a definite refusal of a service's own
// volume or container: the Engine received and rejected it, so the service
// alone is marked not started, after the bounded attempts of the other
// service steps. An unknown outcome keeps its fence; a refusal the workspace
// would share still fails the sandbox in serviceStepFailed.
func (c *Controller) refusedServiceResource(record Record, index int, step LifecycleStep, observed appRuntime.ProvisioningResult, err error, reason, text string) (bool, error) {
	if observed.Outcome != appRuntime.OutcomeRejected {
		return false, nil
	}
	if record.Lifecycle.Provision.UncertainStep == step {
		// A rejected mutation created nothing: there is no fence to resolve.
		lifecycle := record.Lifecycle.Clone()
		lifecycle.Provision.UncertainStep = ""
		record.Lifecycle = lifecycle
	}
	return true, c.serviceStepFailed(record, index, step, err, func() (ServiceStartFailure, *ServiceObservation) {
		observation := c.serviceIdentity(record, index)
		return *notStarted(observation, reason, text), &observation
	})
}

// serviceStartFailed settles one service as failed, with Ready still false,
// and moves provisioning to the next service or to the workspace.
func (c *Controller) serviceStartFailed(record Record, index int, failure ServiceStartFailure, observation *ServiceObservation) error {
	lifecycle := record.Lifecycle.Clone()
	now := c.now().UTC()
	failure.At = now
	settleService(&lifecycle.Provision.Spec.ServiceSteps[index], failure)
	op := lifecycle.Provision.OperationID
	lifecycle.Provision.Step = StepEnsureServiceImage
	if nextService(lifecycle.Provision.Spec) < 0 {
		lifecycle.Provision.Step = workspaceEnsureStep(lifecycle.Provision.Spec)
	}
	// The next service starts with its own attempt budget.
	lifecycle.Provision.DispatchAttempts, lifecycle.Provision.UncertainStep, lifecycle.Provision.StepStartedAt = 0, "", now
	updated, applied, err := c.commit(record, op, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	if err == nil && applied {
		c.audit(LifecycleObservation{Action: "service_start_failed", SessionID: record.ID, OperationID: op, Step: string(record.Lifecycle.Provision.Step),
			Reason: failure.ReasonCode, Outcome: "degraded", Service: observation})
		c.Notify(updated.ID)
	}
	return err
}

func settleService(step *FrozenServiceStep, failure ServiceStartFailure) {
	step.Ready, step.Health, step.HealthFailures = false, "degraded", 3
	step.StartFailure, step.StartRetryAt = &failure, nil
}

// settleServiceStarts marks every service still to start as failed once the
// sandbox's time for service starts has run out, and goes to the workspace.
func (c *Controller) settleServiceStarts(record Record) error {
	lifecycle := record.Lifecycle.Clone()
	now := c.now().UTC()
	current := nextService(lifecycle.Provision.Spec)
	var audited *ServiceObservation
	for index := range lifecycle.Provision.Spec.ServiceSteps {
		step := &lifecycle.Provision.Spec.ServiceSteps[index]
		if step.Ready || failedAtStart(*step) {
			continue
		}
		observation := c.serviceIdentity(record, index)
		failure := ServiceStartFailure{Stage: ServiceNotStarted, ReasonCode: "service_start_budget_exhausted", At: now,
			Message: observation.subject() + " was not started: the sandbox's time for service starts ran out"}
		if index == current && lifecycle.Provision.Step == StepObserveService {
			observation = c.diagnoseService(record, index)
			audited = &observation
			// A container still awaiting its first start was never started;
			// otherwise the text claims no start it cannot show.
			if observation.Diagnosis.ContainerState != "created" {
				failure.Stage, failure.Message = ServiceNotReady, observation.subject()+" was not ready before the sandbox's time for service starts ran out"
				if cause := observation.cause(); cause != "" {
					failure.Message += ": " + cause
				}
			}
		}
		failure.Message = boundedServiceText(failure.Message)
		settleService(step, failure)
	}
	op := lifecycle.Provision.OperationID
	lifecycle.Provision.Step = workspaceEnsureStep(lifecycle.Provision.Spec)
	updated, applied, err := c.commit(record, op, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	if err == nil && applied {
		c.audit(LifecycleObservation{Action: "service_start_failed", SessionID: record.ID, OperationID: op, Step: string(record.Lifecycle.Provision.Step),
			Reason: "service_start_budget_exhausted", Outcome: "degraded", Service: audited})
		c.Notify(updated.ID)
	}
	return err
}

// serviceNotReady settles the current service after its readiness bound.
func (c *Controller) serviceNotReady(record Record) error {
	index := nextService(record.Lifecycle.Provision.Spec)
	observation := c.diagnoseService(record, index)
	failure := ServiceStartFailure{Stage: ServiceNotReady, ReasonCode: "service_health_timeout", Message: boundedServiceText(observation.failureText())}
	return c.serviceStartFailed(record, index, failure, &observation)
}

// serviceExited settles a service whose process exited during startup, with
// its exit code and the end of its log.
func (c *Controller) serviceExited(record Record, index int, exitCode int) error {
	observation := c.diagnoseService(record, index)
	code := exitCode
	failure := ServiceStartFailure{Stage: ServiceExited, ReasonCode: "service_exited", ExitCode: &code, Message: boundedServiceText(observation.exitText(exitCode))}
	return c.serviceStartFailed(record, index, failure, &observation)
}

func (c *Controller) imageStartFailure(record Record, index int, err error) (ServiceStartFailure, *ServiceObservation) {
	observation := c.serviceIdentity(record, index)
	failure := ServiceStartFailure{Stage: ServiceNotStarted, ReasonCode: "service_image_unavailable",
		Message: observation.subject() + ": the image could not be downloaded; no start was attempted"}
	if errors.Is(err, appRuntime.ErrCachedImagePlatform) {
		failure.ReasonCode = "image_platform_mismatch"
		failure.Message = observation.subject() + ": the Docker Engine has this image for another platform; no start was attempted"
	}
	failure.Message = boundedServiceText(failure.Message)
	return failure, &observation
}

func (c *Controller) observationStartFailure(record Record, index int) (ServiceStartFailure, *ServiceObservation) {
	observation := c.diagnoseService(record, index)
	text := observation.subject() + " could not be observed while it started"
	if cause := observation.cause(); cause != "" {
		text += ": " + cause
	}
	return ServiceStartFailure{Stage: ServiceNotReady, ReasonCode: "service_observation_failed", Message: boundedServiceText(text)}, &observation
}

// serviceIdentity names a frozen service for texts and audit events.
func (c *Controller) serviceIdentity(record Record, index int) ServiceObservation {
	spec, err := frozenServiceSpec(record, index)
	if err != nil {
		return ServiceObservation{DiagnosisError: "service_manifest_missing"}
	}
	return ServiceObservation{ID: spec.Manifest.ID, Image: spec.Manifest.Image, Version: spec.Manifest.Version, Mode: spec.Manifest.MongoMode}
}

// serviceTextLimit bounds the stored and public start failure text.
const serviceTextLimit = 512

func boundedServiceText(text string) string {
	runes := []rune(text)
	if len(runes) <= serviceTextLimit {
		return text
	}
	return string(runes[:serviceTextLimit-1]) + "…"
}

func (o ServiceObservation) exitText(exitCode int) string {
	text := fmt.Sprintf("%s exited during startup with code %d", o.subject(), exitCode)
	if o.Diagnosis.OOMKilled {
		text += " after running out of memory"
	}
	if line := o.lastLogLine(); line != "" {
		text += ": " + line
	}
	return text
}

func (o ServiceObservation) lastLogLine() string {
	if tail := o.Diagnosis.LogTail; len(tail) > 0 {
		return tail[len(tail)-1]
	}
	return ""
}
