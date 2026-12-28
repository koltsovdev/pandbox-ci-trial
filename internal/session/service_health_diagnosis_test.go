package session

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// diagnosingRuntime is a budget runtime whose service never becomes ready
// and which explains why when asked.
type diagnosingRuntime struct {
	*budgetRuntime
	diagnosis appRuntime.ServiceDiagnosis
	err       error
	asked     []appRuntime.ServiceResourceSpec
}

func (r *diagnosingRuntime) DiagnoseService(_ context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ServiceDiagnosis, error) {
	r.asked = append(r.asked, spec)
	return r.diagnosis, r.err
}

type lifecycleEvents struct {
	mu     sync.Mutex
	events []LifecycleObservation
}

func (o *lifecycleEvents) ObserveLifecycle(event LifecycleObservation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
}

func (o *lifecycleEvents) action(name string) *LifecycleObservation {
	o.mu.Lock()
	defer o.mu.Unlock()
	for index := range o.events {
		if o.events[index].Action == name {
			return &o.events[index]
		}
	}
	return nil
}

// timeOutService drives the fixture's service past its readiness budget. The
// service alone is settled; the sandbox does not fail.
func timeOutService(t *testing.T, runtime appRuntime.ProvisioningRuntime) (Record, *lifecycleEvents) {
	t.Helper()
	base, repo, budget, now := budgetFixture(t)
	budget.ready = false
	record := repo.records["budget"]
	record.Lifecycle.Provision.Spec.Environment.Services[0].Version = "8.0.34"
	record.Lifecycle.Provision.Spec.Environment.Services[0].MongoMode = "replica_set"
	repo.records["budget"] = record
	if runtime == nil {
		runtime = budget
	} else {
		runtime.(*diagnosingRuntime).budgetRuntime = budget
	}
	controller, err := NewController(context.Background(), 1, repo, runtime, budget, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.now, controller.jitter = base.now, base.jitter
	events := &lifecycleEvents{}
	controller.SetObserver(events)
	record, _ = controller.DriveAccepted(context.Background(), "budget")
	if record.Lifecycle.Provision.Step != StepObserveService {
		t.Fatalf("fixture did not reach service observation: %+v", record.Lifecycle.Provision)
	}
	*now = record.Lifecycle.Provision.StepStartedAt.Add(2 * time.Minute)
	record, _ = controller.DriveAccepted(context.Background(), "budget")
	failure := record.Lifecycle.Provision.Spec.ServiceSteps[0].StartFailure
	if record.Status == StateFailed || failure == nil || failure.ReasonCode != "service_health_timeout" || events.action("provisioning_failed") != nil {
		t.Fatalf("service timeout was not settled on its own: status=%s failure=%+v", record.Status, failure)
	}
	return record, events
}

func startFailureMessage(record Record) string {
	return record.Lifecycle.Provision.Spec.ServiceSteps[0].StartFailure.Message
}

func TestServiceHealthTimeoutNamesTheDiagnosedCause(t *testing.T) {
	exit := 1
	runtime := &diagnosingRuntime{diagnosis: appRuntime.ServiceDiagnosis{ContainerState: "running", RestartCount: 1, ReadinessExit: &exit, ReadinessOutput: "MongoServerError: no replset config has been received", LogTail: []string{"waiting for replica set config"}}}
	record, events := timeOutService(t, runtime)
	want := "MongoDB 8.0.34 (replica set) did not become ready within 2 minutes: the readiness check exited with code 1: MongoServerError: no replset config has been received"
	if got := startFailureMessage(record); got != want || record.Failure != "" {
		t.Fatalf("service failure = %q (sandbox failure %q), want %q", got, record.Failure, want)
	}
	if len(runtime.asked) != 1 || runtime.asked[0].Manifest.ID != "mongo" || runtime.asked[0].SessionID != "budget" {
		t.Fatalf("diagnosed specs = %+v", runtime.asked)
	}
	failed := events.action("service_start_failed")
	if failed == nil || failed.Reason != "service_health_timeout" || failed.Outcome != "degraded" || failed.Service == nil {
		t.Fatalf("service_start_failed event = %+v", failed)
	}
	service := failed.Service
	if service.ID != "mongo" || service.Image != "mongo@sha256:fixture" || service.Version != "8.0.34" || service.Mode != "replica_set" || service.Diagnosis.ReadinessOutput != runtime.diagnosis.ReadinessOutput || len(service.Diagnosis.LogTail) != 1 || service.Diagnosis.RestartCount != 1 {
		t.Fatalf("audit service observation = %+v", service)
	}
}

func TestServiceHealthTimeoutCauses(t *testing.T) {
	timedOut, failedCheck, oomExit := readinessTimedOutExit, 2, 137
	for name, test := range map[string]struct {
		observation ServiceObservation
		want        string
	}{
		"missing container": {ServiceObservation{ID: "redis", Version: "7.4.6", Diagnosis: appRuntime.ServiceDiagnosis{ContainerState: "missing"}}, "Redis 7.4.6 did not become ready within 2 minutes: the service container is missing"},
		"out of memory":     {ServiceObservation{ID: "postgres", Version: "17.6", Diagnosis: appRuntime.ServiceDiagnosis{ContainerState: "exited", ExitCode: &oomExit, OOMKilled: true}}, "PostgreSQL 17.6 did not become ready within 2 minutes: the service container exited with code 137 after running out of memory"},
		"check timed out":   {ServiceObservation{ID: "mongo", Version: "8.0.34", Diagnosis: appRuntime.ServiceDiagnosis{ContainerState: "running", ReadinessExit: &timedOut}}, "MongoDB 8.0.34 did not become ready within 2 minutes: the readiness check timed out"},
		"check output only": {ServiceObservation{ID: "mongo", Diagnosis: appRuntime.ServiceDiagnosis{ContainerState: "running", ReadinessExit: &failedCheck}}, "MongoDB did not become ready within 2 minutes: the readiness check exited with code 2"},
		"diagnosis failed":  {ServiceObservation{ID: "mongo", Version: "8.0.34", DiagnosisError: "diagnosis_failed"}, "MongoDB 8.0.34 did not become ready within 2 minutes: the cause could not be diagnosed"},
	} {
		if got := test.observation.failureText(); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}

func TestServiceHealthTimeoutWithoutDiagnoserStillNamesTheService(t *testing.T) {
	record, events := timeOutService(t, nil)
	if got := startFailureMessage(record); got != "MongoDB 8.0.34 (replica set) did not become ready within 2 minutes: the cause could not be diagnosed" {
		t.Fatalf("service failure = %q", got)
	}
	if failed := events.action("service_start_failed"); failed == nil || failed.Service == nil || failed.Service.DiagnosisError != "diagnosis_unsupported" {
		t.Fatalf("service_start_failed event = %+v", failed)
	}
}
