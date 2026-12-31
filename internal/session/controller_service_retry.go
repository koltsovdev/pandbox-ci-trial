package session

import (
	"context"
	"errors"
	"reflect"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

var (
	errServiceImageMaterializer = errors.New("service image materializer is unavailable")
	errServiceInstanceProbe     = errors.New("service instance probe is unavailable")
)

// serviceRetryPoll paces the sandbox observation while a retried service
// starts.
const serviceRetryPoll = 2 * time.Second

const serviceRetryAdmissionTimeout = 5 * time.Second

func (c *Controller) admitServiceRetry(ctx context.Context, ownerID, id, serviceID string) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	writeCtx, cancel := context.WithTimeout(c.ctx, serviceRetryAdmissionTimeout)
	defer cancel()
	updated, err := c.repository.RequestServiceRetry(writeCtx, ownerID, id, serviceID, c.generation, c.now().UTC())
	if err != nil {
		return Record{}, err
	}
	c.notifyChange(updated.OwnerID)
	c.Notify(id)
	return updated, nil
}

// retryingService is a service that never started in this sandbox and whose
// explicit retry runs.
func retryingService(step FrozenServiceStep) bool {
	return !step.Ready && step.Health == "recovering"
}

// retryServiceStarts does the due part of each explicit retry and commits it
// before the sandbox observation goes on, so a long download, or a later
// failure of that observation, cannot lose what the retry did.
func (c *Controller) retryServiceStarts(record Record) (Record, bool, error) {
	lifecycle := record.Lifecycle.Clone()
	for index, step := range lifecycle.Provision.Spec.ServiceSteps {
		if retryingService(step) {
			c.retryServiceStart(record, &lifecycle.Provision.Spec.ServiceSteps[index], index)
		}
	}
	if reflect.DeepEqual(lifecycle.Provision.Spec.ServiceSteps, record.Lifecycle.Provision.Spec.ServiceSteps) {
		return record, true, nil
	}
	return c.commit(record, "", LifecyclePatch{Lifecycle: lifecycle})
}

// retryServiceStart drives the explicit retry of a service that never became
// ready here. While its fresh container is not in place (StartRetryAt unset)
// the pass prepares one; then it observes that container's start, bounded
// from the moment it was in place, as observe_service is at provisioning.
func (c *Controller) retryServiceStart(record Record, step *FrozenServiceStep, index int) {
	services, err := c.serviceRuntime()
	if err != nil {
		c.logger.Error("retry service start", "session_id", record.ID, "error", err)
		return
	}
	observation := c.serviceIdentity(record, index)
	spec, err := frozenServiceSpec(record, index)
	if err != nil {
		c.settleRetry(record, step, notStarted(observation, "service_manifest_missing", " has no frozen manifest"), &observation)
		return
	}
	if step.StartRetryAt == nil {
		adopted, failure := c.prepareRetry(record, step, index, spec, services)
		switch {
		case failure != nil:
			c.settleRetry(record, step, failure, &observation)
			return
		case adopted:
			c.markRetryReady(step, c.now().UTC())
			return
		}
	}
	// The Ready observation stays tied to the instance recorded for this
	// retry, as the probe and the removal are.
	spec.ContainerID = step.ContainerID
	c.observeRetriedStart(record, step, index, spec, services)
}

// prepareRetry puts a container in place. A recorded container that runs and
// passes its readiness check is adopted as it is: a slow service that became
// healthy, or a replacement whose retry a rollback interrupted. A completed
// "not ready" removes that exact container, by its ID, and the image, the
// volume and a container under the service's name are ensured; Ensure adopts
// our own replacement left by a pass whose commit was lost. A check its own
// time limit ended is such a "not ready" here: the container runs but does
// not answer within the check's limit, so it is replaced; its data stays on
// the volume. Its service may not have had its whole readiness bound: a start
// also settles after its third failed observation (serviceStepFailed), so a
// Retry can replace a slow service whose observations failed if its check
// still times out. A check that gives no answer keeps the existing container:
// nothing is removed, created or started, and the retry settles and can be
// asked again.
func (c *Controller) prepareRetry(record Record, step *FrozenServiceStep, index int, spec appRuntime.ServiceResourceSpec, services appRuntime.ServiceResourceRuntime) (bool, *ServiceStartFailure) {
	observation := c.serviceIdentity(record, index)
	if step.ContainerID != "" {
		recorded := spec
		recorded.ContainerID = step.ContainerID
		ready, err := c.recordedServiceReady(services, recorded)
		switch {
		case errors.Is(err, appRuntime.ErrServiceCheckTimedOut):
			c.logger.Warn("service retry replaces a container whose readiness check timed out", "session_id", record.ID, "service_id", step.ID)
		case err != nil:
			c.logger.Warn("service retry could not check the recorded container", "session_id", record.ID, "service_id", step.ID, "error", err)
			return false, notStarted(observation, "service_check_failed", ": its container could not be checked; the existing container was kept and no start was attempted")
		case ready:
			return true, nil
		}
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		err = services.DeleteServiceContainer(ctx, recorded)
		cancel()
		if err != nil {
			c.logger.Warn("service retry could not remove the failed container", "session_id", record.ID, "service_id", step.ID, "error", err)
			return false, notStarted(observation, "service_container_unavailable", ": its failed container could not be removed; no start was attempted")
		}
	}
	if err := c.retryImage(record, spec); err != nil {
		c.logger.Warn("service retry image unavailable", "session_id", record.ID, "service_id", step.ID, "error", err)
		failure, _ := c.imageStartFailure(record, index, err)
		return false, &failure
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if observed, err := services.EnsureServiceVolume(ctx, spec); provisioningOutcomeError(observed, err) != nil {
		return false, notStarted(observation, "service_volume_unavailable", ": its volume could not be prepared; no start was attempted")
	}
	observed, err := services.EnsureServiceContainer(ctx, spec)
	if err := provisioningOutcomeError(observed, err); err != nil {
		c.logger.Warn("service retry container unavailable", "session_id", record.ID, "service_id", step.ID, "error", err)
		return false, notStarted(observation, "service_container_unavailable", ": its container could not be created; no start was attempted")
	}
	placed := c.now().UTC()
	step.ImageMaterialized, step.VolumeConfirmed = true, true
	step.ContainerID, step.StartRetryAt = observed.Sandbox.ContainerID, &placed
	return false, nil
}

// recordedServiceReady checks the recorded container without starting or
// removing it. Only a nil error is an answer; prepareRetry also reads
// ErrServiceCheckTimedOut as one.
func (c *Controller) recordedServiceReady(services appRuntime.ServiceResourceRuntime, spec appRuntime.ServiceResourceSpec) (bool, error) {
	probe, ok := services.(appRuntime.ServiceInstanceProbe)
	if !ok {
		return false, errServiceInstanceProbe
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return probe.ServiceInstanceReady(ctx, spec)
}

func (c *Controller) markRetryReady(step *FrozenServiceStep, observedAt time.Time) {
	started := c.now().UTC()
	step.Ready, step.Health, step.HealthFailures, step.ObservedAt = true, "ready", 0, observedAt
	step.StartFailure, step.StartRetryAt, step.StartedAt = nil, nil, &started
}

func (c *Controller) retryImage(record Record, spec appRuntime.ServiceResourceSpec) error {
	materializer, ok := c.sandbox.(appRuntime.ImageMaterializer)
	if !ok || record.Environment == nil {
		return errServiceImageMaterializer
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
	defer cancel()
	_, err := materializer.EnsureImage(ctx, spec.Manifest.Image, record.Environment.Platform)
	return err
}

// observeRetriedStart settles the retried start: an exit at once, ready, or
// unready past serviceReadyBound. Otherwise the next observation looks again.
func (c *Controller) observeRetriedStart(record Record, step *FrozenServiceStep, index int, spec appRuntime.ServiceResourceSpec, services appRuntime.ServiceResourceRuntime) {
	starter, ok := services.(appRuntime.ServiceStartObserver)
	if !ok {
		observation := c.serviceIdentity(record, index)
		c.settleRetry(record, step, &ServiceStartFailure{Stage: ServiceNotReady, ReasonCode: "service_observation_failed", Message: observation.subject() + " could not be observed while it started"}, &observation)
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	observed, err := starter.ObserveServiceStart(ctx, spec)
	cancel()
	switch {
	case err == nil && observed.Exited:
		diagnosed := c.diagnoseService(record, index)
		code := observed.ExitCode
		c.settleRetry(record, step, &ServiceStartFailure{Stage: ServiceExited, ReasonCode: "service_exited", ExitCode: &code, Message: diagnosed.exitText(code)}, &diagnosed)
	case err == nil && observed.Ready:
		c.markRetryReady(step, observed.ObservedAt)
	case !c.now().UTC().Before(step.StartRetryAt.Add(serviceReadyBound)):
		diagnosed := c.diagnoseService(record, index)
		c.settleRetry(record, step, &ServiceStartFailure{Stage: ServiceNotReady, ReasonCode: "service_health_timeout", Message: diagnosed.failureText()}, &diagnosed)
	case err != nil:
		c.logger.Warn("service retry observation pending", "session_id", record.ID, "service_id", step.ID, "error", err)
	}
}

func (c *Controller) settleRetry(record Record, step *FrozenServiceStep, failure *ServiceStartFailure, observation *ServiceObservation) {
	settled := *failure
	settled.At, settled.Message = c.now().UTC(), boundedServiceText(settled.Message)
	settleService(step, settled)
	c.audit(LifecycleObservation{Action: "service_start_failed", SessionID: record.ID, Step: "retry_service", Reason: settled.ReasonCode, Outcome: "degraded", Service: observation})
}

func notStarted(observation ServiceObservation, reason, text string) *ServiceStartFailure {
	return &ServiceStartFailure{Stage: ServiceNotStarted, ReasonCode: reason, Message: observation.subject() + text}
}
