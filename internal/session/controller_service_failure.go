package session

import (
	"context"
	"fmt"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	serviceDiagnosisTimeout = 10 * time.Second
	// GNU timeout exits 124 when the 4-second readiness bound fires and 137
	// when its kill-after grace period also expires.
	readinessTimedOutExit = 124
	readinessKilledExit   = 137
)

// ServiceObservation identifies a sidecar service and, after a readiness
// timeout, the runtime's bounded and redacted diagnosis of it.
type ServiceObservation struct {
	ID, Image, Version, Mode string
	Diagnosis                appRuntime.ServiceDiagnosis
	DiagnosisError           string
}

// diagnoseService names one frozen service and, when the runtime can, adds its
// bounded and redacted diagnosis: container state, readiness check, log tail.
func (c *Controller) diagnoseService(record Record, index int) ServiceObservation {
	spec, err := frozenServiceSpec(record, index)
	if err != nil {
		return ServiceObservation{DiagnosisError: "service_manifest_missing"}
	}
	observation := ServiceObservation{ID: spec.Manifest.ID, Image: spec.Manifest.Image, Version: spec.Manifest.Version, Mode: spec.Manifest.MongoMode}
	diagnoser, ok := c.runtime.(appRuntime.ServiceDiagnoser)
	if !ok {
		observation.DiagnosisError = "diagnosis_unsupported"
		return observation
	}
	// During provisioning the diagnosis stays within the sandbox's deadline;
	// a retry in an open sandbox, later than that deadline, gets its own.
	ctx, cancel := context.WithTimeout(c.ctx, serviceDiagnosisTimeout)
	if record.Status == StateProvisioning {
		cancel()
		ctx, cancel = c.provisionContext(record, serviceDiagnosisTimeout)
	}
	defer cancel()
	diagnosis, err := diagnoser.DiagnoseService(ctx, spec)
	if err != nil {
		c.logger.Warn("service readiness diagnosis failed", "session_id", record.ID, "service_id", spec.Manifest.ID, "error", err)
		observation.DiagnosisError = "diagnosis_failed"
		return observation
	}
	observation.Diagnosis = diagnosis
	return observation
}

func (o ServiceObservation) failureText() string {
	text := o.subject() + " did not become ready within 2 minutes"
	if cause := o.cause(); cause != "" {
		text += ": " + cause
	}
	return text
}

func (o ServiceObservation) subject() string {
	names := map[string]string{"mongo": "MongoDB", "postgres": "PostgreSQL", "redis": "Redis"}
	name, ok := names[o.ID]
	if !ok {
		return "Service"
	}
	if o.Version != "" {
		name += " " + o.Version
	}
	if o.Mode == "replica_set" {
		name += " (replica set)"
	}
	return name
}

func (o ServiceObservation) cause() string {
	diagnosis := o.Diagnosis
	switch {
	case o.DiagnosisError != "":
		return "the cause could not be diagnosed"
	case diagnosis.ContainerState == "missing":
		return "the service container is missing"
	case diagnosis.ContainerState != "running":
		return stoppedContainerCause(diagnosis)
	case diagnosis.ReadinessExit == nil:
		return diagnosis.ReadinessOutput
	default:
		return readinessCause(*diagnosis.ReadinessExit, diagnosis.ReadinessOutput)
	}
}

func stoppedContainerCause(diagnosis appRuntime.ServiceDiagnosis) string {
	cause := "the service container is " + diagnosis.ContainerState
	if diagnosis.ContainerState == "exited" {
		cause = "the service container exited"
	}
	if diagnosis.ExitCode != nil {
		cause += fmt.Sprintf(" with code %d", *diagnosis.ExitCode)
	}
	if diagnosis.OOMKilled {
		cause += " after running out of memory"
	}
	if tail := diagnosis.LogTail; len(tail) > 0 {
		cause += ": " + tail[len(tail)-1]
	}
	return cause
}

func readinessCause(exitCode int, output string) string {
	switch exitCode {
	case 0:
		return "the service became ready only after the deadline"
	case readinessTimedOutExit, readinessKilledExit:
		return "the readiness check timed out"
	}
	cause := fmt.Sprintf("the readiness check exited with code %d", exitCode)
	if output != "" {
		cause += ": " + output
	}
	return cause
}
