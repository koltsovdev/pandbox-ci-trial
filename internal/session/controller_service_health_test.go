package session

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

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

// cadenceRuntime is a service on a fake clock: a stopped one is started by
// any observation, a hung one runs but fails its readiness command.
type cadenceRuntime struct {
	appRuntime.ProvisioningRuntime
	appRuntime.ServiceResourceRuntime
	now             func() time.Time
	stopped, hung   bool
	checks, running int
}

func (r *cadenceRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	r.checks++
	if r.stopped {
		r.stopped = false
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending, ObservedAt: r.now()}, nil
	}
	if r.hung {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending, ObservedAt: r.now()}, nil
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, ObservedAt: r.now()}, nil
}

// checksOnly hides ObserveServiceRunning: the observer as it was before.
type checksOnly struct{ *cadenceRuntime }

type runningCadenceRuntime struct{ *cadenceRuntime }

func (r runningCadenceRuntime) ObserveServiceRunning(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	r.running++
	if r.stopped {
		r.stopped = false
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending, ObservedAt: r.now()}, nil
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, ObservedAt: r.now()}, nil
}

func cadenceRecord() (Record, Lifecycle) {
	record := Record{ID: "service-cadence", Status: StateReady, Environment: &environment.Resolution{Services: []environment.Service{{ID: "mongo", Version: "7.0.30", Image: "mongo@sha256:fixture", PlatformDigest: "sha256:fixture"}}}}
	record.Lifecycle.Provision.OperationID = "create-service-cadence"
	record.Lifecycle.Provision.Spec.Fingerprint = "frozen"
	record.Lifecycle.Provision.Spec.Environment = record.Environment
	record.Lifecycle.Provision.Spec.ServiceSteps = []FrozenServiceStep{{ID: "mongo", Ready: true, Health: "ready"}}
	return record, record.Lifecycle.Clone()
}

// A Ready sandbox is observed every 10 seconds. A healthy service runs its
// readiness command (mongosh for Mongo) once a minute instead of on every
// observation; a stopped one is still started on the next observation, and
// a hung one is still degraded by three failed checks.
func TestHealthyServiceRunsItsReadinessCommandOncePerMinute(t *testing.T) {
	const tick = 10 * time.Second
	start := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	observe := func(services appRuntime.ProvisioningRuntime, clock *time.Time, record Record, lifecycle *Lifecycle, ticks int) {
		controller := &Controller{ctx: context.Background(), runtime: services, now: func() time.Time { return *clock }, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
		for range ticks {
			controller.observeServiceHealth(record, lifecycle)
			*clock = clock.Add(tick)
		}
	}

	// Ten minutes of a healthy service: 60 checks before, 10 now.
	for _, tc := range []struct {
		name            string
		running         bool
		checks, inspect int
	}{{"before", false, 60, 0}, {"now", true, 10, 50}} {
		clock := start
		fake := &cadenceRuntime{now: func() time.Time { return clock }}
		var services appRuntime.ProvisioningRuntime = checksOnly{fake}
		if tc.running {
			services = runningCadenceRuntime{fake}
		}
		record, lifecycle := cadenceRecord()
		observe(services, &clock, record, &lifecycle, 60)
		step := lifecycle.Provision.Spec.ServiceSteps[0]
		if fake.checks != tc.checks || fake.running != tc.inspect || step.Health != "ready" || step.HealthFailures != 0 {
			t.Fatalf("%s: %d readiness commands and %d running observations in ten minutes, step %+v", tc.name, fake.checks, fake.running, step)
		}
		t.Logf("%s: %d readiness commands in ten minutes", tc.name, fake.checks)
	}

	// A service that stops is started on the next observation, counted as a
	// failure, and confirmed by its readiness command on the one after.
	clock := start
	fake := &cadenceRuntime{now: func() time.Time { return clock }}
	record, lifecycle := cadenceRecord()
	observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 2)
	fake.stopped = true
	observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 1)
	if step := lifecycle.Provision.Spec.ServiceSteps[0]; fake.stopped || step.Health != "recovering" || step.HealthFailures != 1 {
		t.Fatalf("stopped service was not started within one observation: %+v", step)
	}
	checks := fake.checks
	observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 1)
	if step := lifecycle.Provision.Spec.ServiceSteps[0]; fake.checks != checks+1 || step.Health != "ready" || step.HealthFailures != 0 || !step.ObservedAt.Equal(clock.Add(-tick)) {
		t.Fatalf("restarted service was not confirmed by its readiness command: %+v", step)
	}

	// A service that hangs while running fails the check at most a minute
	// later; the next two observations check it again and degrade it.
	clock = start
	fake = &cadenceRuntime{now: func() time.Time { return clock }}
	record, lifecycle = cadenceRecord()
	observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 1)
	fake.hung = true
	hungAt := clock
	elapsed := time.Duration(0)
	for lifecycle.Provision.Spec.ServiceSteps[0].Health != "degraded" && elapsed < 5*time.Minute {
		observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 1)
		elapsed = clock.Sub(hungAt)
	}
	if step := lifecycle.Provision.Spec.ServiceSteps[0]; step.Health != "degraded" || step.HealthFailures != 3 || elapsed > 80*time.Second {
		t.Fatalf("hung service was not degraded by three failed checks within 80 s: after %s, %+v", elapsed, step)
	}

	// A confirmation stamped an hour ahead of the controller's clock (the wall
	// clock stepped back) is due: the next observation runs the readiness
	// command and takes its confirmation.
	clock = start
	fake = &cadenceRuntime{now: func() time.Time { return clock }}
	record, lifecycle = cadenceRecord()
	lifecycle.Provision.Spec.ServiceSteps[0].ObservedAt = start.Add(time.Hour)
	observe(runningCadenceRuntime{fake}, &clock, record, &lifecycle, 1)
	if step := lifecycle.Provision.Spec.ServiceSteps[0]; fake.checks != 1 || fake.running != 0 || !step.ObservedAt.Equal(start) {
		t.Fatalf("a confirmation ahead of the clock skipped the readiness command: %d readiness commands, %d running observations, %+v", fake.checks, fake.running, step)
	}
}
