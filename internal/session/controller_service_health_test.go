package session

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type serviceHealthRuntime struct {
	appRuntime.ProvisioningRuntime
	appRuntime.ServiceResourceRuntime
	ready bool
	calls int
}

func (r *serviceHealthRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	r.calls++
	outcome := appRuntime.OutcomePending
	if r.ready {
		outcome = appRuntime.OutcomeConfirmed
	}
	return appRuntime.ProvisioningResult{Outcome: outcome}, nil
}

func TestReadyServiceHealthHasBoundedRecoveryWithoutLosingTerminal(t *testing.T) {
	runtime := &serviceHealthRuntime{}
	controller := &Controller{ctx: context.Background(), runtime: runtime, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	record := Record{ID: "service-health", Status: StateReady, Environment: &environment.Resolution{Services: []environment.Service{{ID: "mongo", Version: "4.4.29", Image: "mongo@sha256:fixture", PlatformDigest: "sha256:fixture"}}}}
	record.Lifecycle.Provision.OperationID = "create-service-health"
	record.Lifecycle.Provision.Spec.Fingerprint = "frozen"
	record.Lifecycle.Provision.Spec.Environment = record.Environment
	record.Lifecycle.Provision.Spec.ServiceSteps = []FrozenServiceStep{{ID: "mongo", Ready: true, Health: "ready"}}
	lifecycle := record.Lifecycle.Clone()
	for index := range 3 {
		controller.observeServiceHealth(record, &lifecycle)
		if lifecycle.Provision.Spec.ServiceSteps[0].HealthFailures != index+1 {
			t.Fatalf("attempt %d was not counted", index+1)
		}
	}
	if lifecycle.Provision.Spec.ServiceSteps[0].Health != "degraded" || record.Status != StateReady {
		t.Fatalf("degraded service changed workspace state: %+v", lifecycle.Provision.Spec.ServiceSteps[0])
	}
	record.Lifecycle = lifecycle
	projected := publicRecord(record)
	if len(projected.Services) != 1 || projected.Services[0].State != "degraded" {
		t.Fatalf("service health was not projected: %+v", projected.Services)
	}
	runtime.ready = true
	controller.observeServiceHealth(record, &lifecycle)
	if runtime.calls != 3 {
		t.Fatalf("degraded service restarted without explicit retry: %d probes", runtime.calls)
	}
	lifecycle.Provision.Spec.ServiceSteps[0].Health = "recovering"
	lifecycle.Provision.Spec.ServiceSteps[0].HealthFailures = 0
	controller.observeServiceHealth(record, &lifecycle)
	if lifecycle.Provision.Spec.ServiceSteps[0].Health != "ready" || runtime.calls != 4 {
		t.Fatalf("explicit retry did not restore health: %+v calls=%d", lifecycle.Provision.Spec.ServiceSteps[0], runtime.calls)
	}
}
