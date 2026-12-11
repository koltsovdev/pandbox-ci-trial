package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func openSandbox(t *testing.T, c *Controller, now *time.Time) Record {
	t.Helper()
	return driveUntil(t, c, now, 2*time.Second, 4*time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
}

func serviceStep(record Record, id string) FrozenServiceStep {
	for _, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
		if step.ID == id {
			return step
		}
	}
	return FrozenServiceStep{}
}

func retryService(t *testing.T, repo *sessionRepo, id string) {
	t.Helper()
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryService(context.Background(), "owner", "budget", id); err != nil {
		t.Fatal(err)
	}
}

// Item 1: the runtime reports an exit it saw only after the readiness check
// was refused. That service is marked exited 1, the next one starts, and the
// workspace opens.
func TestServiceExitSeenAfterTheReadinessCheckIsThatServiceOnly(t *testing.T) {
	c, _, r, now := startFixture(t, fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	record := openSandbox(t, c, now)
	mongo, redis := serviceStep(record, "mongo"), serviceStep(record, "redis")
	if record.Status != StateReady || record.ContainerID == "" {
		t.Fatalf("the workspace did not open: %s %q", record.Status, record.Failure)
	}
	if mongo.Ready || mongo.StartFailure == nil || mongo.StartFailure.Stage != ServiceExited || mongo.StartFailure.ExitCode == nil || *mongo.StartFailure.ExitCode != 1 {
		t.Fatalf("mongo = %+v failure=%+v", mongo, mongo.StartFailure)
	}
	if !redis.Ready || redis.StartedAt == nil || r.observed["redis"] == 0 {
		t.Fatalf("the next service did not start: %+v", redis)
	}
}

// Item 3a: a definite refusal of a service's own volume or container marks
// that service not started; the next service and the workspace go on. A
// refusal the workspace would share still fails the sandbox.
func TestDefiniteServiceResourceRefusalSettlesThatServiceOnly(t *testing.T) {
	refused := appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeRejected, Reason: "invalid_runtime_spec"}
	for _, tc := range []struct {
		name, reason string
		volume       bool
		result       appRuntime.ProvisioningResult
		fails        bool
	}{
		{name: "volume", reason: "service_volume_unavailable", volume: true, result: refused},
		{name: "container", reason: "service_container_unavailable", result: refused},
		{name: "transient refusal", reason: "service_volume_unavailable", volume: true, result: appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeRejected, Reason: "dependency_unavailable"}},
		{name: "permission denied", volume: true, result: appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeRejected, Reason: "permission_denied"}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, r, now := startFixture(t, fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6"))
			mutations := 0
			r.onMutation = func() { mutations++ }
			if tc.volume {
				r.volumeResult["mongo"] = tc.result
			} else {
				r.containerResult["mongo"] = tc.result
			}
			record := openSandbox(t, c, now)
			if tc.fails {
				if record.Status != StateFailed {
					t.Fatalf("a shared refusal did not fail the sandbox: %s", record.Status)
				}
				return
			}
			tries := 1
			if !appRuntime.PermanentProvisioningError(&appRuntime.ProvisioningFault{Reason: tc.result.Reason}) {
				tries = serviceStartAttempts
			}
			mongo := serviceStep(record, "mongo")
			if record.Status != StateReady || mongo.StartFailure == nil || mongo.StartFailure.Stage != ServiceNotStarted || mongo.StartFailure.ReasonCode != tc.reason || mutations != tries {
				t.Fatalf("status=%s mongo=%+v failure=%+v mutations=%d", record.Status, mongo, mongo.StartFailure, mutations)
			}
			if redis := serviceStep(record, "redis"); !redis.Ready || record.Lifecycle.Provision.UncertainStep != "" {
				t.Fatalf("redis=%+v uncertain=%q", redis, record.Lifecycle.Provision.UncertainStep)
			}
		})
	}
}

// Item 3b: an unanswered container create that reaches the services'
// cutoff is resolved before the services are settled: an owned container is
// adopted and recorded, a foreign one still fails the sandbox.
func TestServicesCutoffResolvesAnUnansweredCreateFirst(t *testing.T) {
	owned := appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: "mongo-owned"}}
	for _, tc := range []struct {
		name         string
		observed     appRuntime.ProvisioningResult
		diagnosisErr error
		stage        string
	}{
		// The adopted container was never started: settled as not started.
		{name: "owned", observed: owned, stage: ServiceNotStarted},
		// Its state is unknown: not ready, without claiming a start.
		{name: "owned, undiagnosed", observed: owned, diagnosisErr: errors.New("engine unavailable"), stage: ServiceNotReady},
		{name: "foreign", observed: appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeIdentityConflict}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
			r.containerResult["mongo"] = appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown, Reason: "outcome_unknown"}
			// The reply is lost, and the services' time runs out meanwhile.
			r.onMutation = func() {
				*now = serviceStartDeadline(repo.records["budget"].Lifecycle.Provision).Add(time.Second)
			}
			r.resource["mongo"] = tc.observed
			r.diagnosis, r.diagnosisErr = appRuntime.ServiceDiagnosis{ContainerState: "created"}, tc.diagnosisErr
			record := openSandbox(t, c, now)
			if tc.name == "foreign" {
				if record.Status != StateFailed {
					t.Fatalf("a foreign container at the cutoff did not fail the sandbox: %s", record.Status)
				}
				return
			}
			mongo := serviceStep(record, "mongo")
			if record.Status != StateReady || mongo.ContainerID != "mongo-owned" || mongo.StartFailure == nil || mongo.StartFailure.ReasonCode != "service_start_budget_exhausted" ||
				mongo.StartFailure.Stage != tc.stage || r.observed["mongo"] != 0 ||
				tc.stage == ServiceNotReady && (strings.Contains(mongo.StartFailure.Message, "started") || strings.Contains(mongo.StartFailure.Message, "become ready")) {
				t.Fatalf("status=%s %q mongo=%+v failure=%+v starts=%d", record.Status, record.Failure, mongo, mongo.StartFailure, r.observed["mongo"])
			}
		})
	}
}

// Item 6: a registry's Retry-After shortly before the services' cutoff does
// not move the next attempt into the time kept for the workspace.
func TestServiceRetryAfterStopsAtTheServicesCutoff(t *testing.T) {
	mongo := fixtureService("mongo", "8.0.29")
	c, repo, r, now := startFixture(t, mongo)
	r.imageErr[mongo.Image] = &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: "dependency_unavailable", RetryAfter: 4 * time.Minute, Cause: errors.New("registry busy")}
	cutoff := serviceStartDeadline(repo.records["budget"].Lifecycle.Provision)
	*now = cutoff.Add(-time.Minute)
	record, _ := c.DriveAccepted(context.Background(), "budget")
	if r.images[mongo.Image] != 1 || record.Lifecycle.NextAttemptAt == nil || !record.Lifecycle.NextAttemptAt.Equal(cutoff) {
		t.Fatalf("pulls=%d next attempt %v, cutoff %s", r.images[mongo.Image], record.Lifecycle.NextAttemptAt, cutoff)
	}
}

// Item 5: a retry long after the provisioning deadline still reads the
// service's diagnosis, so its exit keeps the last log line.
func TestRetryAfterTheProvisioningDeadlineKeepsTheLogLine(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	exit := 14
	r.diagnosis = appRuntime.ServiceDiagnosis{ContainerState: "exited", ExitCode: &exit, LogTail: []string{"Fatal assertion 28831"}}
	record := openSandbox(t, c, now)
	observable(r, record)
	*now = record.Lifecycle.Provision.Deadline.Add(time.Hour)
	retryService(t, repo, "mongo")
	r.starts["mongo"] = []appRuntime.ServiceStart{{Exited: true, ExitCode: 14}}
	record = driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return serviceStep(record, "mongo").Health == "degraded" })
	failure := serviceStep(record, "mongo").StartFailure
	if failure == nil || failure.ExitCode == nil || *failure.ExitCode != 14 || !strings.HasSuffix(failure.Message, ": Fatal assertion 28831") {
		t.Fatalf("after a late retry: %+v", failure)
	}
}

// Item 4: a second service's Retry makes the first one's commit lose its
// compare-and-set after the replacement container was created. The next
// pass adopts that replacement; it is never removed.
func TestRetryKeepsItsReplacementAfterALostCommit(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	r.starts["redis"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	record := openSandbox(t, c, now)
	if serviceStep(record, "mongo").ContainerID != "mongo-1" || serviceStep(record, "redis").ContainerID != "redis-1" {
		t.Fatalf("fixture: %+v", record.Lifecycle.Provision.Spec.ServiceSteps)
	}
	observable(r, record)
	retryService(t, repo, "mongo")
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Ready: true, ObservedAt: now.UTC()}}
	r.starts["redis"] = []appRuntime.ServiceStart{{Ready: true, ObservedAt: now.UTC()}}
	r.onCreateContainer = func(service string) {
		if service == "mongo" {
			r.onCreateContainer = nil
			retryService(t, repo, "redis")
		}
	}
	*now = now.Add(2 * time.Second)
	if lost, _ := c.DriveAccepted(context.Background(), "budget"); serviceStep(lost, "mongo").ContainerID != "mongo-1" || r.containers["mongo"] != "mongo-2" {
		t.Fatalf("the first pass was not lost: stored %+v, under the name %q", serviceStep(lost, "mongo"), r.containers["mongo"])
	}
	record = driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool {
		return serviceStep(record, "mongo").Ready && serviceStep(record, "redis").Ready
	})
	if mongo := serviceStep(record, "mongo"); !mongo.Ready || mongo.ContainerID != "mongo-2" || slices.Contains(r.removedIDs, "mongo-2") || r.created["mongo"] != 2 {
		t.Fatalf("mongo=%+v removed=%q created=%d", mongo, r.removedIDs, r.created["mongo"])
	}
}

// Item 4: a recorded container that became healthy after its start was
// settled is adopted by the Retry as it is: nothing is removed, created or
// started.
func TestRetryAdoptsARecordedServiceThatBecameReady(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}}
	record := openSandbox(t, c, now)
	if step := serviceStep(record, "mongo"); step.StartFailure == nil || step.StartFailure.ReasonCode != "service_health_timeout" || step.ContainerID != "mongo-1" {
		t.Fatalf("fixture: %+v failure=%+v", step, step.StartFailure)
	}
	observable(r, record)
	r.ready["mongo-1"] = true
	observedBefore := r.observed["mongo"]
	retryService(t, repo, "mongo")
	*now = now.Add(2 * time.Second)
	record, _ = c.DriveAccepted(context.Background(), "budget")
	step := serviceStep(record, "mongo")
	if !step.Ready || step.Health != "ready" || step.ContainerID != "mongo-1" || step.StartedAt == nil || step.StartFailure != nil {
		t.Fatalf("not adopted: %+v", step)
	}
	if len(r.removedIDs) != 0 || r.created["mongo"] != 1 || r.observed["mongo"] != observedBefore {
		t.Fatalf("removed=%q created=%d start observations %d -> %d", r.removedIDs, r.created["mongo"], observedBefore, r.observed["mongo"])
	}
}

// The predecessor's whole-lifecycle write keeps a failed service's health
// and drops its start detail. Such a service stays settled: provisioning does
// not start it again or settle it twice, and it is shown degraded without an
// invented exit code or time.
func TestServiceFailedAtStartWithoutItsDetailStaysSettled(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	r.starts["redis"] = []appRuntime.ServiceStart{{}}
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return serviceStep(record, "mongo").StartFailure != nil })
	stored := repo.records["budget"]
	steps := stored.Lifecycle.Provision.Spec.ServiceSteps
	if record.Status != StateProvisioning || steps[0].Health != "degraded" || steps[1].ContainerID == "" {
		t.Fatalf("fixture: %s %+v", record.Status, steps)
	}
	steps[0].StartFailure, steps[0].StartRetryAt, steps[0].StartedAt = nil, nil, nil
	repo.records["budget"] = stored
	// Redis never becomes ready: the services' cutoff settles it alone.
	*now = serviceStartDeadline(stored.Lifecycle.Provision).Add(time.Second)
	record = openSandbox(t, c, now)
	mongo, redis := serviceStep(record, "mongo"), serviceStep(record, "redis")
	if record.Status != StateReady || mongo.StartFailure != nil || mongo.Health != "degraded" || r.created["mongo"] != 1 || r.observed["mongo"] != 2 {
		t.Fatalf("status=%s mongo=%+v created=%d observed=%d", record.Status, mongo, r.created["mongo"], r.observed["mongo"])
	}
	if redis.StartFailure == nil || redis.StartFailure.ReasonCode != "service_start_budget_exhausted" {
		t.Fatalf("redis = %+v", redis)
	}
	if service := projectedService(t, record, "mongo"); service.State != "degraded" || service.StartFailure != nil {
		t.Fatalf("projection = %+v", service)
	}
	facts := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation")
	if len(facts.Services) != 2 || facts.Services[0].State != "degraded" || facts.Services[0].ObservedAt != "" {
		t.Fatalf("agent facts = %+v", facts.Services)
	}
}

// Item R1: a check of the recorded container that gives no answer keeps the
// existing container. The container that may be a working database is
// neither removed nor replaced; the retry settles with that reason, and the
// next Retry, with a working check, adopts it.
func TestRetryChangesNothingWhenTheRecordedContainerCannotBeChecked(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}}
	record := openSandbox(t, c, now)
	observable(r, record)
	// MongoDB became healthy late; reading it now times out.
	r.ready["mongo-1"], r.probeErr["mongo"] = true, context.DeadlineExceeded
	pulls, observedBefore := r.images[fixtureService("mongo", "8.0.29").Image], r.observed["mongo"]
	retryService(t, repo, "mongo")
	*now = now.Add(2 * time.Second)
	record, _ = c.DriveAccepted(context.Background(), "budget")
	step := serviceStep(record, "mongo")
	if step.Ready || step.Health != "degraded" || step.ContainerID != "mongo-1" || step.StartFailure == nil || step.StartFailure.Stage != ServiceNotStarted ||
		step.StartFailure.ReasonCode != "service_check_failed" || !strings.HasSuffix(step.StartFailure.Message, ": its container could not be checked; the existing container was kept and no start was attempted") {
		t.Fatalf("after an unanswered check: %+v failure=%+v", step, step.StartFailure)
	}
	if r.deleted["mongo"] != 0 || len(r.removedIDs) != 0 || r.images[fixtureService("mongo", "8.0.29").Image] != pulls || r.created["mongo"] != 1 || r.observed["mongo"] != observedBefore {
		t.Fatalf("something changed: deletes=%d removed=%q pulls %d->%d created=%d", r.deleted["mongo"], r.removedIDs, pulls, r.images[fixtureService("mongo", "8.0.29").Image], r.created["mongo"])
	}
	delete(r.probeErr, "mongo")
	retryService(t, repo, "mongo")
	*now = now.Add(2 * time.Second)
	record, _ = c.DriveAccepted(context.Background(), "budget")
	if step := serviceStep(record, "mongo"); !step.Ready || step.ContainerID != "mongo-1" || r.deleted["mongo"] != 0 || r.created["mongo"] != 1 {
		t.Fatalf("the next Retry did not adopt it: %+v deletes=%d created=%d", step, r.deleted["mongo"], r.created["mongo"])
	}
}

// When a recorded container still runs and the readiness check is ended by
// its own time limit, the service does not answer: Retry removes that exact
// container and starts a replacement, as for any completed "not ready", so a
// hung service is not kept forever. Its service may not have had its whole
// readiness bound: a start also settles after its third failed observation
// (serviceStepFailed). A check with no answer at all keeps the container (the
// test above).
func TestRetryReplacesARecordedContainerWhoseCheckTimedOut(t *testing.T) {
	c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}}
	record := openSandbox(t, c, now)
	if step := serviceStep(record, "mongo"); step.StartFailure == nil || step.StartFailure.ReasonCode != "service_health_timeout" || step.ContainerID != "mongo-1" {
		t.Fatalf("fixture: %+v failure=%+v", step, step.StartFailure)
	}
	observable(r, record)
	// The hung MongoDB process runs; its readiness check is ended by its limit.
	r.probeErr["mongo"] = fmt.Errorf("check mongo-1: %w", appRuntime.ErrServiceCheckTimedOut)
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Ready: true, ObservedAt: now.UTC()}}
	retryService(t, repo, "mongo")
	record = driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return serviceStep(record, "mongo").Ready })
	step := serviceStep(record, "mongo")
	if !step.Ready || step.Health != "ready" || step.ContainerID != "mongo-2" || step.StartFailure != nil || step.StartedAt == nil {
		t.Fatalf("not replaced: %+v failure=%+v", step, step.StartFailure)
	}
	if !slices.Equal(r.removedIDs, []string{"mongo-1"}) || r.deleted["mongo"] != 1 || r.created["mongo"] != 2 {
		t.Fatalf("removed=%q deletes=%d created=%d", r.removedIDs, r.deleted["mongo"], r.created["mongo"])
	}
}

// Item R2: the Ready observation of a retry stays tied to the instance
// recorded for it. Another healthy container of ours under the name cannot
// make the step Ready while the step records the first one.
func TestRetryObservationStaysOnTheRecordedInstance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded *appRuntime.ServiceStart
		reason   string
	}{
		{name: "recorded gone", reason: "service_health_timeout"},
		{name: "recorded exited", recorded: &appRuntime.ServiceStart{Exited: true, ExitCode: 3}, reason: "service_exited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
			r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
			record := openSandbox(t, c, now)
			observable(r, record)
			retryService(t, repo, "mongo")
			r.starts["mongo"] = []appRuntime.ServiceStart{{}}
			*now = now.Add(2 * time.Second)
			if record, _ = c.DriveAccepted(context.Background(), "budget"); serviceStep(record, "mongo").ContainerID != "mongo-2" || serviceStep(record, "mongo").StartRetryAt == nil {
				t.Fatalf("fixture: %+v", serviceStep(record, "mongo"))
			}
			// Another container of ours, healthy, now holds the name.
			r.containers["mongo"] = "mongo-other"
			r.starts["mongo"] = []appRuntime.ServiceStart{{Ready: true, ObservedAt: now.UTC()}}
			if tc.recorded != nil {
				r.instances["mongo-2"] = *tc.recorded
			}
			record = driveUntil(t, c, now, 2*time.Second, 3*time.Minute, func(record Record) bool { return serviceStep(record, "mongo").Health != "recovering" })
			step := serviceStep(record, "mongo")
			if step.Ready || step.Health != "degraded" || step.ContainerID != "mongo-2" || step.StartFailure == nil || step.StartFailure.ReasonCode != tc.reason {
				t.Fatalf("step=%+v failure=%+v", step, step.StartFailure)
			}
		})
	}
}

// Item R3: the read that follows an exec conflict failed, and the runtime
// returns that read's error alone. Neither a container gone in between nor a
// timeout fails the sandbox: the service takes its ordinary bounded path.
func TestServiceReadFailureAfterAConflictTakesTheBoundedPath(t *testing.T) {
	for name, err := range map[string]error{
		"gone":    fmt.Errorf("container: %w", errdefs.ErrNotFound),
		"timeout": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			c, _, r, now := startFixture(t, fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6"))
			r.startErr["mongo"] = err
			record := openSandbox(t, c, now)
			mongo := serviceStep(record, "mongo")
			if record.Status != StateReady || mongo.StartFailure == nil || mongo.StartFailure.ReasonCode != "service_observation_failed" || r.observed["mongo"] != serviceStartAttempts || !serviceStep(record, "redis").Ready {
				t.Fatalf("status=%s %q mongo=%+v failure=%+v observations=%d", record.Status, record.Failure, mongo, mongo.StartFailure, r.observed["mongo"])
			}
		})
	}
}

// noProbeRuntime is a service runtime that cannot check one recorded
// container: its ServiceInstanceReady does not satisfy the probe.
type noProbeRuntime struct{ *startRuntime }

func (noProbeRuntime) ServiceInstanceReady() {}

// A runtime that cannot check the recorded container gets no answer either:
// the Retry keeps the existing container.
func TestRetryWithoutAProbeChangesNothing(t *testing.T) {
	opener, repo, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	record := openSandbox(t, opener, now)
	observable(r, record)
	runtime := noProbeRuntime{r}
	c, err := NewController(context.Background(), 1, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.now, c.jitter = opener.now, opener.jitter
	retryService(t, repo, "mongo")
	*now = now.Add(2 * time.Second)
	record, _ = c.DriveAccepted(context.Background(), "budget")
	if step := serviceStep(record, "mongo"); step.StartFailure == nil || step.StartFailure.ReasonCode != "service_check_failed" || step.ContainerID != "mongo-1" || r.deleted["mongo"] != 0 || r.created["mongo"] != 1 {
		t.Fatalf("step=%+v failure=%+v deletes=%d created=%d", step, step.StartFailure, r.deleted["mongo"], r.created["mongo"])
	}
}
