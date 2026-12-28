package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/containerd/errdefs"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// startRuntime scripts first starts per service on top of the budget
// fixture: image results, start observations and a diagnosis.
type startRuntime struct {
	*budgetRuntime
	imageErr  map[string]error
	images    map[string]int
	starts    map[string][]appRuntime.ServiceStart
	startErr  map[string]error
	observed  map[string]int
	created   map[string]int
	deleted   map[string]int
	diagnosis appRuntime.ServiceDiagnosis
	// diagnosisErr fails the diagnosis.
	diagnosisErr error
	// Service containers: the one under each service's name, the recorded
	// ones that run and are ready, and every ID a delete removed. probeErr
	// leaves a service's check without an answer; instances is what a start
	// observation of one recorded container reports.
	containers        map[string]string
	ready             map[string]bool
	probeErr          map[string]error
	instances         map[string]appRuntime.ServiceStart
	removedIDs        []string
	onCreateContainer func(service string)
	// Mutations: a definite refusal, or a lost reply, per service; and what
	// the controller then observes of the resource.
	volumeResult    map[string]appRuntime.ProvisioningResult
	containerResult map[string]appRuntime.ProvisioningResult
	resource        map[string]appRuntime.ProvisioningResult
	onMutation      func()
	// The sandbox observation's agent check: an injected failure, and the
	// deadline of the context it was given.
	agentErr      error
	agentDeadline time.Time
	agentSaw      []FrozenServiceStep
	// A slow download, and when it ended.
	imageDelay time.Duration
	imageDone  time.Time
	onImage    func()
}

func (r *startRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.agentDeadline, _ = ctx.Deadline()
	r.agentSaw = r.repository.records[expected.SessionID].Lifecycle.Clone().Provision.Spec.ServiceSteps
	if r.agentErr != nil {
		return nil, r.agentErr
	}
	return r.budgetRuntime.fakeRuntime.OpenAgent(ctx, expected)
}

func (r *startRuntime) EnsureImage(_ context.Context, image, _ string) (string, error) {
	r.images[image]++
	if r.onImage != nil {
		r.onImage()
	}
	if r.imageDelay > 0 {
		time.Sleep(r.imageDelay)
		r.imageDone = time.Now()
	}
	if err := r.imageErr[image]; err != nil {
		return "", err
	}
	return "sha256:fixture", nil
}

// scripted returns a scripted mutation outcome with its fault.
func (r *startRuntime) scripted(results map[string]appRuntime.ProvisioningResult, id string) (appRuntime.ProvisioningResult, error, bool) {
	result, ok := results[id]
	if !ok {
		return result, nil, false
	}
	if r.onMutation != nil {
		r.onMutation()
	}
	return result, &appRuntime.ProvisioningFault{Outcome: result.Outcome, Reason: result.Reason, Cause: errors.New(result.Reason)}, true
}

func (r *startRuntime) EnsureServiceVolume(ctx context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	if result, err, ok := r.scripted(r.volumeResult, spec.Manifest.ID); ok {
		return result, err
	}
	return r.budgetRuntime.EnsureServiceVolume(ctx, spec)
}

// EnsureServiceContainer adopts the container under the service's name, or
// creates the next one.
func (r *startRuntime) EnsureServiceContainer(_ context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	id := spec.Manifest.ID
	if result, err, ok := r.scripted(r.containerResult, id); ok {
		return result, err
	}
	if current := r.containers[id]; current != "" {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: current}}, nil
	}
	r.created[id]++
	r.containers[id] = fmt.Sprintf("%s-%d", id, r.created[id])
	if r.onCreateContainer != nil {
		r.onCreateContainer(id)
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: r.containers[id]}}, nil
}

// DeleteServiceContainer removes the recorded container only; without a
// recorded ID, the one under the name.
func (r *startRuntime) DeleteServiceContainer(_ context.Context, spec appRuntime.ServiceResourceSpec) error {
	id := spec.Manifest.ID
	r.deleted[id]++
	target := spec.ContainerID
	if target == "" {
		target = r.containers[id]
	}
	if target != "" && r.containers[id] == target {
		r.removedIDs = append(r.removedIDs, target)
		delete(r.containers, id)
	}
	return nil
}

func (r *startRuntime) ServiceInstanceReady(_ context.Context, spec appRuntime.ServiceResourceSpec) (bool, error) {
	if err := r.probeErr[spec.Manifest.ID]; err != nil {
		return false, err
	}
	return r.containers[spec.Manifest.ID] == spec.ContainerID && r.ready[spec.ContainerID], nil
}

func (r *startRuntime) ObserveServiceResource(ctx context.Context, spec appRuntime.ServiceResourceSpec, kind string) (appRuntime.ProvisioningResult, error) {
	if result, ok := r.resource[spec.Manifest.ID]; ok {
		return result, nil
	}
	return r.budgetRuntime.ObserveServiceResource(ctx, spec, kind)
}

// ObserveServiceStart plays the script of a service; its last entry repeats.
// Without a script the service is ready. With a recorded ID it observes that
// instance, as the Engine inspects it by ID: a recorded instance no longer
// under the name reports its own state, or is not found.
func (r *startRuntime) ObserveServiceStart(_ context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ServiceStart, error) {
	id := spec.Manifest.ID
	r.observed[id]++
	if err := r.startErr[id]; err != nil {
		return appRuntime.ServiceStart{}, err
	}
	if spec.ContainerID != "" && spec.ContainerID != r.containers[id] {
		if instance, ok := r.instances[spec.ContainerID]; ok {
			return instance, nil
		}
		return appRuntime.ServiceStart{}, fmt.Errorf("container %s: %w", spec.ContainerID, errdefs.ErrNotFound)
	}
	script := r.starts[id]
	if len(script) == 0 {
		return appRuntime.ServiceStart{Ready: true, ObservedAt: time.Now().UTC()}, nil
	}
	if len(script) > 1 {
		r.starts[id] = script[1:]
	}
	return script[0], nil
}

func (r *startRuntime) DiagnoseService(ctx context.Context, _ appRuntime.ServiceResourceSpec) (appRuntime.ServiceDiagnosis, error) {
	if err := ctx.Err(); err != nil {
		return appRuntime.ServiceDiagnosis{}, err
	}
	return r.diagnosis, r.diagnosisErr
}

func startFixture(t *testing.T, services ...environment.Service) (*Controller, *sessionRepo, *startRuntime, *time.Time) {
	t.Helper()
	base, repo, budget, now := budgetFixture(t)
	record := repo.records["budget"]
	record.OwnerID = "owner"
	record.Lifecycle.Provision.Spec.Environment.Services = services
	record.Lifecycle.Provision.Spec.ServiceSteps = nil
	for _, service := range services {
		record.Lifecycle.Provision.Spec.ServiceSteps = append(record.Lifecycle.Provision.Spec.ServiceSteps, FrozenServiceStep{ID: service.ID})
	}
	repo.records["budget"] = record
	runtime := &startRuntime{budgetRuntime: budget, imageErr: map[string]error{}, images: map[string]int{}, starts: map[string][]appRuntime.ServiceStart{},
		startErr: map[string]error{}, observed: map[string]int{}, created: map[string]int{}, deleted: map[string]int{},
		containers: map[string]string{}, ready: map[string]bool{}, probeErr: map[string]error{}, instances: map[string]appRuntime.ServiceStart{},
		volumeResult:    map[string]appRuntime.ProvisioningResult{},
		containerResult: map[string]appRuntime.ProvisioningResult{}, resource: map[string]appRuntime.ProvisioningResult{}}
	controller, err := NewController(context.Background(), 1, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.now, controller.jitter = base.now, base.jitter
	return controller, repo, runtime, now
}

// observable lets the ready observation find the workspace this fixture
// created, so a retry runs where it runs in an open sandbox.
func observable(r *startRuntime, record Record) {
	r.inspectSandbox = &appRuntime.Sandbox{ContainerID: record.ContainerID, SessionID: record.ID, Role: appRuntime.RoleWorkspace, OperationID: record.Lifecycle.Provision.OperationID,
		SpecFingerprint: record.Lifecycle.Provision.Spec.Fingerprint, ImageID: record.Lifecycle.Provision.Spec.BaseImage, Running: true,
		RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
}

func fixtureService(id, version string) environment.Service {
	return environment.Service{ID: id, Version: version, Image: id + "@sha256:fixture-" + id, PlatformDigest: "sha256:fixture"}
}

// driveUntil advances the fixture clock in steps until done or the limit.
func driveUntil(t *testing.T, c *Controller, now *time.Time, step, limit time.Duration, done func(Record) bool) Record {
	t.Helper()
	record, _ := c.DriveAccepted(context.Background(), "budget")
	for elapsed := time.Duration(0); !done(record) && elapsed < limit; elapsed += step {
		*now = now.Add(step)
		record, _ = c.DriveAccepted(context.Background(), "budget")
	}
	return record
}

func settled(record Record, id string) *ServiceStartFailure {
	for _, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
		if step.ID == id {
			return step.StartFailure
		}
	}
	return nil
}

func projectedService(t *testing.T, record Record, id string) ServiceProjection {
	t.Helper()
	for _, service := range publicRecord(record).Services {
		if service.ID == id {
			return service
		}
	}
	t.Fatalf("service %s is not projected", id)
	return ServiceProjection{}
}

// The owner's case: MongoDB exits on this host. It is started once, its exit
// is a confirmed outcome that advances at once, and the sandbox opens.
func TestServiceThatExitsAtFirstStartIsMarkedAndTheSandboxOpens(t *testing.T) {
	c, _, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	started := *now
	exit := 1
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	r.diagnosis = appRuntime.ServiceDiagnosis{ContainerState: "exited", ExitCode: &exit, LogTail: []string{`{"msg":"Fatal assertion","attr":{"id":28831}}`}}
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
	if record.Status != StateReady {
		t.Fatalf("the sandbox did not open: %s %q", record.Status, record.Failure)
	}
	if waited := now.Sub(started); waited >= serviceReadyBound {
		t.Fatalf("a confirmed exit waited %s", waited)
	}
	if r.observed["mongo"] != 2 {
		t.Fatalf("the exited service was observed %d times, want the start and its exit only", r.observed["mongo"])
	}
	step := record.Lifecycle.Provision.Spec.ServiceSteps[0]
	if step.Ready || step.Health != "degraded" {
		t.Fatalf("service step = %+v", step)
	}
	service := projectedService(t, record, "mongo")
	failure := service.StartFailure
	if service.State != "degraded" || failure == nil || failure.Stage != ServiceExited || failure.ReasonCode != "service_exited" ||
		failure.ExitCode == nil || *failure.ExitCode != 1 || failure.ObservedAt.IsZero() ||
		failure.Message != `MongoDB 8.0.29 exited during startup with code 1: {"msg":"Fatal assertion","attr":{"id":28831}}` {
		t.Fatalf("projection = %+v failure=%+v", service, failure)
	}
	if !publicRecord(record).ReadyForWork {
		t.Fatal("a degraded service took away ready_for_work")
	}
	facts := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation")
	if len(facts.Services) != 1 || facts.Services[0].State != "degraded" || facts.Services[0].ObservedAt == "" {
		t.Fatalf("agent facts = %+v", facts.Services)
	}
}

// An image that cannot be obtained settles that service only. A transient
// failure gets its bounded tries; a permanent one settles at once. No
// container is created for it, and the next service still starts.
func TestServiceImageFailureSettlesOnlyThatService(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		err          error
		tries        int
	}{
		{name: "the registry stays unavailable", reason: "service_image_unavailable", err: errors.New("pull frozen image: connection reset"), tries: 3},
		{name: "a cached image of another platform", reason: "image_platform_mismatch", err: fmt.Errorf("%w: %w", appRuntime.ErrCachedImagePlatform, errdefs.ErrInvalidArgument), tries: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mongo, redis := fixtureService("mongo", "8.0.29"), fixtureService("redis", "7.4.6")
			c, _, r, now := startFixture(t, mongo, redis)
			r.imageErr[mongo.Image] = tc.err
			record := driveUntil(t, c, now, 15*time.Second, 4*time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
			if record.Status != StateReady {
				t.Fatalf("the sandbox did not open: %s %q", record.Status, record.Failure)
			}
			failure := settled(record, "mongo")
			if failure == nil || failure.Stage != ServiceNotStarted || failure.ReasonCode != tc.reason || r.images[mongo.Image] != tc.tries {
				t.Fatalf("mongo: failure=%+v pulls=%d", failure, r.images[mongo.Image])
			}
			if r.created["mongo"] != 0 || r.observed["mongo"] != 0 {
				t.Fatalf("a service without its image got a container (%d) or a start (%d)", r.created["mongo"], r.observed["mongo"])
			}
			if redis := record.Lifecycle.Provision.Spec.ServiceSteps[1]; !redis.Ready || redis.StartFailure != nil || redis.StartedAt == nil {
				t.Fatalf("the next service did not start: %+v", redis)
			}
		})
	}
}

// Optional services share one bound: several unready services cannot use
// the time the workspace needs. Past it, every service still to start is
// settled and provisioning goes to the workspace.
func TestServiceStartsShareOneBoundBeforeTheWorkspace(t *testing.T) {
	services := []environment.Service{fixtureService("mongo", "8.0.29"), fixtureService("postgres", "17.6"), fixtureService("redis", "7.4.6"), fixtureService("redis-cache", "7.4.6")}
	c, _, r, now := startFixture(t, services...)
	for _, service := range services {
		r.starts[service.ID] = []appRuntime.ServiceStart{{}}
	}
	record, _ := c.DriveAccepted(context.Background(), "budget")
	bound := serviceStartDeadline(record.Lifecycle.Provision)
	record = driveUntil(t, c, now, 10*time.Second, 9*time.Minute, func(record Record) bool {
		return !serviceStartStep(record.Lifecycle.Provision.Step) && nextService(record.Lifecycle.Provision.Spec) < 0
	})
	if now.After(bound.Add(10 * time.Second)) {
		t.Fatalf("services left provisioning at %s, after their bound %s", now.Format(time.TimeOnly), bound.Format(time.TimeOnly))
	}
	want := []struct{ stage, reason string }{
		{ServiceNotReady, "service_health_timeout"}, {ServiceNotReady, "service_health_timeout"},
		{ServiceNotReady, "service_start_budget_exhausted"}, {ServiceNotStarted, "service_start_budget_exhausted"},
	}
	for index, service := range services {
		failure := settled(record, service.ID)
		if failure == nil || failure.Stage != want[index].stage || failure.ReasonCode != want[index].reason {
			t.Fatalf("%s: failure = %+v, want %+v", service.ID, failure, want[index])
		}
	}
	if r.observed["redis-cache"] != 0 {
		t.Fatal("a service was started after the bound")
	}
	if record.Status == StateFailed {
		t.Fatalf("the sandbox failed: %q", record.Failure)
	}
}

// A resource that is not the one this sandbox created is not a service
// problem: the sandbox fails as before.
func TestServiceIdentityMismatchStillFailsTheSandbox(t *testing.T) {
	c, _, r, now := startFixture(t, fixtureService("mongo", "8.0.29"))
	r.startErr["mongo"] = appRuntime.ErrSandboxIdentityMismatch
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
	if record.Status != StateFailed || settled(record, "mongo") != nil {
		t.Fatalf("status=%s failure=%+v", record.Status, settled(record, "mongo"))
	}
}

// Retry covers a service with no container yet: after a failed image at
// start, the explicit retry obtains the image, creates the volume and a
// container, and starts it, in the same open sandbox.
func TestRetryStartsAServiceThatHasNoContainerYet(t *testing.T) {
	mongo := fixtureService("mongo", "8.0.29")
	c, repo, r, now := startFixture(t, mongo)
	r.imageErr[mongo.Image] = fmt.Errorf("%w: %w", appRuntime.ErrCachedImagePlatform, errdefs.ErrInvalidArgument)
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
	if record.Status != StateReady || settled(record, "mongo") == nil || r.created["mongo"] != 0 {
		t.Fatalf("fixture: status=%s failure=%+v containers=%d", record.Status, settled(record, "mongo"), r.created["mongo"])
	}
	workspace := record.ContainerID
	observable(r, record)
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryService(context.Background(), "owner", record.ID, "mongo"); err != nil {
		t.Fatal(err)
	}
	retrying := repo.records[record.ID]
	if projected := projectedService(t, retrying, "mongo"); projected.State != "recovering" || projected.StartFailure == nil {
		t.Fatalf("while retrying: %+v", projected)
	}
	// The operator fixed the image; it starts on its first observation.
	delete(r.imageErr, mongo.Image)
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Ready: true, ObservedAt: now.UTC()}}
	record = driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool {
		return len(record.Lifecycle.Provision.Spec.ServiceSteps) == 1 && record.Lifecycle.Provision.Spec.ServiceSteps[0].Ready
	})
	step := record.Lifecycle.Provision.Spec.ServiceSteps[0]
	if !step.Ready || step.Health != "ready" || step.StartFailure != nil || step.ContainerID != "mongo-1" || step.StartedAt == nil || !step.StartedAt.Equal(now.UTC()) {
		t.Fatalf("after the retry: %+v", step)
	}
	// No container was recorded: Ensure alone, nothing removed.
	if r.images[mongo.Image] != 2 || r.created["mongo"] != 1 || r.deleted["mongo"] != 0 || record.ContainerID != workspace || record.Status != StateReady {
		t.Fatalf("pulls=%d containers=%d removed=%d workspace %s -> %s status=%s", r.images[mongo.Image], r.created["mongo"], r.deleted["mongo"], workspace, record.ContainerID, record.Status)
	}
	if projected := projectedService(t, record, "mongo"); projected.State != "ready" || projected.StartFailure != nil {
		t.Fatalf("after the retry: %+v", projected)
	}
}

// A retry that fails again keeps the service degraded with the new cause.
func TestRetryOfAServiceThatExitsAgainKeepsItDegraded(t *testing.T) {
	mongo := fixtureService("mongo", "8.0.29")
	c, repo, r, now := startFixture(t, mongo)
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 1}}
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
	first := settled(record, "mongo")
	if record.Status != StateReady || first == nil {
		t.Fatalf("fixture: status=%s failure=%+v", record.Status, first)
	}
	observable(r, record)
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryService(context.Background(), "owner", record.ID, "mongo"); err != nil {
		t.Fatal(err)
	}
	r.starts["mongo"] = []appRuntime.ServiceStart{{}, {Exited: true, ExitCode: 14}}
	record = driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool {
		failure := settled(record, "mongo")
		return failure != nil && failure.ExitCode != nil && *failure.ExitCode == 14
	})
	step := record.Lifecycle.Provision.Spec.ServiceSteps[0]
	if step.Ready || step.Health != "degraded" || step.StartFailure == nil || *step.StartFailure.ExitCode != 14 || r.deleted["mongo"] != 1 || r.created["mongo"] != 2 {
		t.Fatalf("after a failed retry: %+v failure=%+v removed=%d created=%d", step, step.StartFailure, r.deleted["mongo"], r.created["mongo"])
	}
}

// A retried service that runs but never becomes ready is settled after its
// readiness bound, counted like at provisioning from when its container
// exists: a slow download does not use it. The open sandbox is not touched.
func TestRetryOfAServiceThatNeverBecomesReadyIsBounded(t *testing.T) {
	c, _, r, now, mongo := settledForRetry(t)
	delete(r.imageErr, mongo.Image)
	r.starts["mongo"] = []appRuntime.ServiceStart{{}}
	clicked := now.UTC()
	// The download takes 90 s.
	r.onImage = func() { *now = now.Add(90 * time.Second) }
	pending, _ := c.DriveAccepted(context.Background(), "budget")
	r.onImage = nil
	created := pending.Lifecycle.Provision.Spec.ServiceSteps[0].StartRetryAt
	if created == nil || !created.Equal(clicked.Add(90*time.Second)) {
		t.Fatalf("the readiness bound starts at %v, want after the 90 s download from %s", created, clicked)
	}
	// While it starts, the sandbox is observed every serviceRetryPoll.
	if pending.Lifecycle.NextAttemptAt == nil || !pending.Lifecycle.NextAttemptAt.Equal(now.UTC().Add(serviceRetryPoll)) {
		t.Fatalf("next observation of a starting retry: %v, now %s", pending.Lifecycle.NextAttemptAt, now.UTC())
	}
	// Two minutes after the click it is still within its own bound.
	record := driveUntil(t, c, now, 2*time.Second, clicked.Add(serviceReadyBound+30*time.Second).Sub(now.UTC()), func(Record) bool { return false })
	if step := record.Lifecycle.Provision.Spec.ServiceSteps[0]; step.Health != "recovering" {
		t.Fatalf("settled 2 minutes after the click, during its own bound: %+v failure=%+v", step, step.StartFailure)
	}
	record = driveUntil(t, c, now, 2*time.Second, 5*time.Minute, func(record Record) bool {
		return record.Lifecycle.Provision.Spec.ServiceSteps[0].Health == "degraded"
	})
	step := record.Lifecycle.Provision.Spec.ServiceSteps[0]
	if step.Health != "degraded" || step.StartFailure == nil || step.StartFailure.ReasonCode != "service_health_timeout" || step.StartFailure.Stage != ServiceNotReady {
		t.Fatalf("after a retry that never became ready: %+v failure=%+v", step, step.StartFailure)
	}
	if waited := step.StartFailure.At.Sub(*created); waited < serviceReadyBound || waited > serviceReadyBound+serviceRetryPoll {
		t.Fatalf("the retry was settled %s after its container", waited)
	}
	if record.Status != StateReady || r.images[mongo.Image] != 2 {
		t.Fatalf("the sandbox changed: %s %q, pulls %d", record.Status, record.Failure, r.images[mongo.Image])
	}
}

// settledForRetry opens a sandbox whose MongoDB never started, makes its
// workspace observable and starts an explicit retry.
func settledForRetry(t *testing.T) (*Controller, *sessionRepo, *startRuntime, *time.Time, environment.Service) {
	t.Helper()
	mongo := fixtureService("mongo", "8.0.29")
	c, repo, r, now := startFixture(t, mongo)
	r.imageErr[mongo.Image] = fmt.Errorf("%w: %w", appRuntime.ErrCachedImagePlatform, errdefs.ErrInvalidArgument)
	record := driveUntil(t, c, now, 2*time.Second, time.Minute, func(record Record) bool { return record.Status == StateReady || record.Status == StateFailed })
	if record.Status != StateReady || settled(record, "mongo") == nil {
		t.Fatalf("fixture: status=%s failure=%+v", record.Status, settled(record, "mongo"))
	}
	observable(r, record)
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryService(context.Background(), "owner", record.ID, "mongo"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Second)
	return c, repo, r, now, mongo
}

// The retry is committed before the rest of the sandbox observation: when
// the agent check fails afterwards, the settled outcome is kept and the
// download is not repeated.
func TestRetryOutcomeSurvivesAFailedAgentCheck(t *testing.T) {
	c, repo, r, now, mongo := settledForRetry(t)
	r.imageErr[mongo.Image] = errors.New("pull frozen image: connection reset")
	r.agentErr = errors.New("agent unavailable")
	_, _ = c.DriveAccepted(context.Background(), "budget")
	if len(r.agentSaw) != 1 || r.agentSaw[0].Health != "degraded" {
		t.Fatalf("the retry was not stored before the agent check: %+v", r.agentSaw)
	}
	for range 4 {
		*now = now.Add(30 * time.Second)
		_, _ = c.DriveAccepted(context.Background(), "budget")
	}
	step := repo.records["budget"].Lifecycle.Provision.Spec.ServiceSteps[0]
	if step.Health != "degraded" || step.StartFailure == nil || step.StartFailure.ReasonCode != "service_image_unavailable" {
		t.Fatalf("after a failed agent check: %+v failure=%+v", step, step.StartFailure)
	}
	if pulls := r.images[mongo.Image]; pulls != 2 {
		t.Fatalf("%d pulls, want the start and one retry", pulls)
	}
}

// The agent check after a retry gets a context of its own, not what the
// download left of the observation's.
func TestAgentCheckAfterARetryHasItsOwnDeadline(t *testing.T) {
	c, _, r, _, mongo := settledForRetry(t)
	delete(r.imageErr, mongo.Image)
	r.imageDelay = 300 * time.Millisecond
	if _, err := c.DriveAccepted(context.Background(), "budget"); err != nil {
		t.Fatal(err)
	}
	if r.images[mongo.Image] != 2 || r.agentDeadline.IsZero() {
		t.Fatalf("pulls=%d agent deadline=%s", r.images[mongo.Image], r.agentDeadline)
	}
	if left := r.agentDeadline.Sub(r.imageDone); left < 9900*time.Millisecond {
		t.Fatalf("the agent check had %s after the download", left)
	}
}
