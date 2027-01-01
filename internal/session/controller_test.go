package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type createBarrierRuntime struct {
	fakeRuntime
	mu        sync.Mutex
	calls     int
	committed chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (r *createBarrierRuntime) EnsureWorkspace(ctx context.Context, spec appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	r.once.Do(func() { close(r.committed) })
	select {
	case <-ctx.Done():
		return appRuntime.ProvisioningResult{}, ctx.Err()
	case <-r.release:
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: "workspace", SessionID: spec.SessionID, Role: appRuntime.RoleWorkspace, OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint}}, nil
}

func TestControllerC01CreateCommitWindowHasSingleOwner(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &createBarrierRuntime{committed: make(chan struct{}), release: make(chan struct{})}
	now := time.Now().UTC()
	record := Record{ID: "c01", OwnerID: "owner", IdempotencyKey: "c01", Status: StateProvisioning, SandboxImage: "image", Environment: &environment.Resolution{WorkspaceImage: "image"}, Lifecycle: NewLifecycle("c01", now), CreatedAt: now, UpdatedAt: now}
	if outcome, err := repository.InsertSessionIntent(context.Background(), record, 0); err != nil || outcome != LifecycleApplied {
		t.Fatalf("insert=%s err=%v", outcome, err)
	}
	controller, err := NewController(context.Background(), 7, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), ControllerConfig{Workers: 4, QueueItems: 16, ScanPage: 8, ScanEvery: time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.Start()
	defer controller.Close()
	controller.Notify(record.ID)
	select {
	case <-runtime.committed:
	case <-time.After(time.Second):
		t.Fatal("workspace create was not reached")
	}
	for range 100 {
		controller.Notify(record.ID)
	}
	runtime.mu.Lock()
	calls := runtime.calls
	runtime.mu.Unlock()
	if calls != 1 {
		t.Fatalf("creates while response blocked=%d, want 1", calls)
	}
	close(runtime.release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ready, completed, err := controller.Wait(ctx, record.ID, func(value Record) bool { return value.Status == StateReady })
	if err != nil || !completed {
		t.Fatalf("ready=%+v completed=%v err=%v", ready, completed, err)
	}
	runtime.mu.Lock()
	calls = runtime.calls
	runtime.mu.Unlock()
	if calls != 1 {
		t.Fatalf("total creates=%d, want 1", calls)
	}
}

func TestProvisioningBindsProcessProfileBeforeWorkspaceMaterialization(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	now := time.Now().UTC()
	record := Record{ID: "profile-binding", OwnerID: "owner", IdempotencyKey: "profile-binding", Status: StateProvisioning, SandboxImage: "image", Environment: &environment.Resolution{WorkspaceImage: "image"}, Lifecycle: NewLifecycle("profile-binding", now), CreatedAt: now, UpdatedAt: now}
	if outcome, err := repository.InsertSessionIntent(context.Background(), record, 0); err != nil || outcome != LifecycleApplied {
		t.Fatalf("insert=%s err=%v", outcome, err)
	}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()
	result, err := controller.DriveAccepted(context.Background(), record.ID)
	if err != nil || result.Status != StateReady {
		t.Fatalf("provisioned=%+v err=%v", result, err)
	}
	plan := result.Lifecycle.Provision.Spec.Preparation
	if result.RuntimeContract != appRuntime.CurrentContractDigest() || result.RuntimeIncarnation == "" || result.RuntimeProfile.ID != "sandbox-user-v1" ||
		plan.TargetIncarnation != result.RuntimeIncarnation || plan.TargetProfileID != result.RuntimeProfile.ID || plan.TargetProfileDigest != result.RuntimeProfile.Digest {
		t.Fatalf("durable process binding=%+v plan=%+v", result.RuntimeProfile, plan)
	}
	if plan.SpecFingerprint == "" || plan.SpecFingerprint == result.Lifecycle.Provision.Spec.Fingerprint {
		t.Fatalf("initializer dispatch fingerprint was not bound to runtime identity: %+v", plan)
	}
}

func TestControllerRejectsSessionWithoutFrozenEnvironmentBeforeCreatingResources(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	record := Record{ID: "missing-environment", OwnerID: "owner", Status: StateProvisioning, SandboxImage: "image", Lifecycle: NewLifecycle("missing-environment", now)}
	repository.records[record.ID] = record
	runtime := &fakeRuntime{}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	result, err := controller.DriveAccepted(context.Background(), record.ID)
	if err != nil || result.Status != StateFailed || result.Failure != "accepted session has no frozen environment" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(runtime.specs) != 0 {
		t.Fatalf("workspace was created without a frozen environment: %+v", runtime.specs)
	}
}

type countingLifecycleRepo struct {
	*sessionRepo
	muCounts sync.Mutex
	reads    map[string]int
}

func (r *countingLifecycleRepo) SessionByID(ctx context.Context, id string) (Record, error) {
	r.muCounts.Lock()
	r.reads[id]++
	r.muCounts.Unlock()
	return r.sessionRepo.SessionByID(ctx, id)
}

func TestControllerC07C08BoundedNotificationOverflowScansEveryDuePage(t *testing.T) {
	now := time.Now().UTC()
	base := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	for index := range 80 {
		id := fmt.Sprintf("due-%03d", index)
		lifecycle := NewLifecycle(id, now)
		lifecycle.OwnerGeneration = 9
		base.records[id] = Record{ID: id, Status: StateDeleted, Lifecycle: lifecycle}
	}
	repository := &countingLifecycleRepo{sessionRepo: base, reads: map[string]int{}}
	runtime := &fakeRuntime{}
	controller, err := NewController(context.Background(), 9, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), ControllerConfig{Workers: 2, QueueItems: 16, ScanPage: 7, ScanEvery: time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.Start()
	defer controller.Close()
	for repeat := range 20 {
		for index := range 80 {
			controller.Notify(fmt.Sprintf("due-%03d", (index+repeat)%80))
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		repository.muCounts.Lock()
		seen := len(repository.reads)
		repository.muCounts.Unlock()
		if seen == 80 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("due scan saw %d/80 sessions; dropped=%d", seen, controller.DroppedNotifications())
		}
		time.Sleep(time.Millisecond)
	}
	if controller.DroppedNotifications() == 0 {
		t.Fatal("overflow fixture did not exercise bounded notification channel")
	}
}

func TestControllerC11OldGenerationCommitIsFenced(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	record := Record{ID: "generation", Status: StateProvisioning, Lifecycle: NewLifecycle("generation", now)}
	repository.records[record.ID] = record
	first, outcome, err := repository.ClaimSessionLifecycle(context.Background(), record.ID, 1, 10, now)
	if err != nil || outcome != LifecycleApplied {
		t.Fatalf("first claim = %s, %v", outcome, err)
	}
	second, outcome, err := repository.ClaimSessionLifecycle(context.Background(), record.ID, first.Lifecycle.Revision, 11, now)
	if err != nil || outcome != LifecycleApplied {
		t.Fatalf("second claim = %s, %v", outcome, err)
	}
	_, outcome, err = repository.CommitSessionLifecycle(context.Background(), record.ID, first.Lifecycle.Revision, 10, first.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: first.Lifecycle}, now)
	if err != nil || outcome != LifecycleConflict {
		t.Fatalf("stale commit = %s, %v", outcome, err)
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Lifecycle.OwnerGeneration != second.Lifecycle.OwnerGeneration || current.Lifecycle.Revision != second.Lifecycle.Revision {
		t.Fatalf("stale owner changed record: %+v", current.Lifecycle)
	}
}

type cancelAwareRuntime struct {
	fakeRuntime
	entered chan struct{}
	exited  chan struct{}
}

func (r *cancelAwareRuntime) EnsureWorkspace(ctx context.Context, _ appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	close(r.entered)
	<-ctx.Done()
	close(r.exited)
	return appRuntime.ProvisioningResult{}, ctx.Err()
}

func TestControllerC12ShutdownWaitsForExternalStepAndStartsNothingElse(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("shutdown", now)
	lifecycle.Provision.Step = StepEnsureWorkspace
	lifecycle.Provision.Spec = FrozenProvisionSpec{BaseImage: "image", Fingerprint: stringsOf("a", 64)}
	repository.records["shutdown"] = Record{ID: "shutdown", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &cancelAwareRuntime{entered: make(chan struct{}), exited: make(chan struct{})}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), ControllerConfig{Workers: 1, QueueItems: 16, ScanPage: 8, ScanEvery: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.Start()
	controller.Notify("shutdown")
	select {
	case <-runtime.entered:
	case <-time.After(time.Second):
		t.Fatal("external step did not start")
	}
	if err := controller.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.exited:
	default:
		t.Fatal("Close returned before external step observed cancellation")
	}
}

func TestControllerWaitDeadlineReturnsLastDurableSnapshot(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{
		"waiting": {ID: "waiting", Status: StateProvisioning, Lifecycle: NewLifecycle("waiting", now)},
	}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	record, completed, err := controller.Wait(ctx, "waiting", func(Record) bool { return false })
	if err != nil || completed || record.ID != "waiting" {
		t.Fatalf("wait deadline = record=%+v completed=%v err=%v", record, completed, err)
	}
}

type failingProvisioningRuntime struct{ fakeRuntime }

type permanentPlanner struct{ passProvisioner }

func (permanentPlanner) BuildPreparationPlan(context.Context, Record) (PreparationPlan, error) {
	return PreparationPlan{}, fmt.Errorf("%w: repository ID is invalid", ErrPermanentProvisioning)
}

func (permanentPlanner) MaterializeWorkspace(context.Context, Record, PreparationPlan) (MaterializedWorkspace, error) {
	return MaterializedWorkspace{}, nil
}

func TestControllerPermanentPlanFailureDoesNotRetry(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("invalid-plan", now)
	repository.records["invalid-plan"] = Record{ID: "invalid-plan", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &fakeRuntime{}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, permanentPlanner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	result, err := controller.DriveAccepted(context.Background(), "invalid-plan")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateFailed || result.Lifecycle.Retry.Attempts != 0 {
		t.Fatalf("permanent failure result=%+v", result)
	}
}

func TestControllerPersistsInitializerIncarnationBeforeDispatch(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("initializer-order", now)
	lifecycle.Provision.Step = StepPrepareRepository
	lifecycle.Provision.Spec.Preparation = PreparationPlan{RepositoryID: "public", CloneURL: "https://example.test/repo.git", DefaultBranch: "main", OperationID: "prepare-initializer-order", ExecutionID: "pandbox-init-initializer-order", SpecFingerprint: stringsOf("a", 64)}
	record := Record{ID: "initializer-order", OwnerID: "owner", ContainerID: "workspace", Status: StateProvisioning, Lifecycle: lifecycle}
	repository.records[record.ID] = record
	runtime := &admissionTestRuntime{}
	runtime.onSend = func(value any) {
		encoded, _ := json.Marshal(value)
		var message map[string]any
		_ = json.Unmarshal(encoded, &message)
		if message["type"] != "execution.start" {
			return
		}
		current, _ := repository.SessionByID(context.Background(), record.ID)
		if current.Lifecycle.Provision.Spec.Preparation.TargetIncarnation != "incarnation" {
			t.Errorf("initializer dispatched before incarnation commit: %+v", current.Lifecycle.Provision.Spec.Preparation)
		}
		runtime.reply = map[string]any{"type": "execution.start.result", "request_id": message["request_id"], "execution": map[string]any{"id": lifecycle.Provision.Spec.Preparation.ExecutionID, "status": "running", "runtime_incarnation": "incarnation"}}
	}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	controller.SetFacade(service)
	if err := controller.advance(record.ID); err != nil {
		t.Fatal(err)
	}
}

func (*failingProvisioningRuntime) EnsureWorkspace(context.Context, appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown, Reason: "temporary transport failure"}, errors.New("transport unavailable")
}

func TestControllerC14TransportFailureSchedulesRetryWithoutPermanentFailure(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("retry", now)
	lifecycle.Provision.Step = StepEnsureWorkspace
	lifecycle.Provision.Spec = FrozenProvisionSpec{BaseImage: "image", Fingerprint: stringsOf("a", 64)}
	repository.records["retry"] = Record{ID: "retry", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &failingProvisioningRuntime{}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.advance("retry"); err == nil {
		t.Fatal("dependency failure was not returned")
	}
	current, _ := repository.SessionByID(context.Background(), "retry")
	if current.Status != StateProvisioning || current.Lifecycle.NextAttemptAt == nil || current.Lifecycle.Retry.Reason == "" {
		t.Fatalf("transport failure became permanent: %+v", current)
	}
}

type freezingRuntime struct {
	fakeRuntime
	environment []string
}

func (r *freezingRuntime) FreezeWorkspaceSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	spec.AgentEnvironment = append([]string(nil), r.environment...)
	return spec, nil
}

func TestControllerR13UsesFrozenRuntimeSettingsAfterManagerConfigurationChanges(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("frozen-runtime", now)
	lifecycle.OwnerGeneration = 1
	repository.records["frozen-runtime"] = Record{ID: "frozen-runtime", OwnerID: "owner", Status: StateProvisioning, SandboxImage: "image", Environment: &environment.Resolution{WorkspaceImage: "image"}, Lifecycle: lifecycle, CreatedAt: now, UpdatedAt: now}
	runtime := &freezingRuntime{environment: []string{"PANDBOX_RUNTIME_SCROLLBACK_LINES=10000"}}
	controller, err := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.advance("frozen-runtime"); err != nil {
		t.Fatal(err)
	}
	runtime.environment = []string{"PANDBOX_RUNTIME_SCROLLBACK_LINES=99999"}
	if err := controller.advance("frozen-runtime"); err != nil {
		t.Fatal(err)
	}
	if len(runtime.specs) != 1 || len(runtime.specs[0].AgentEnvironment) != 1 || runtime.specs[0].AgentEnvironment[0] != "PANDBOX_RUNTIME_SCROLLBACK_LINES=10000" {
		t.Fatalf("workspace used mutable runtime settings: %+v", runtime.specs)
	}
	if runtime.specs[0].OutputOwnerID != "owner" {
		t.Fatalf("workspace lost its authenticated output owner at materialization: %+v", runtime.specs[0])
	}
	stored, _ := repository.SessionByID(context.Background(), "frozen-runtime")
	if got := stored.Lifecycle.Provision.Spec.AgentEnvironment; len(got) != 1 || got[0] != "PANDBOX_RUNTIME_SCROLLBACK_LINES=10000" {
		t.Fatalf("frozen spec = %+v", got)
	}
}

type lateWorkspaceRuntime struct {
	fakeRuntime
	observed appRuntime.Sandbox
}

func (r *lateWorkspaceRuntime) ObserveWorkspace(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: r.observed}, nil
}

func TestControllerD01ForceDeleteFindsLateWorkspaceByDurableIdentity(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("late-create", now)
	lifecycle.Provision.Spec = FrozenProvisionSpec{BaseImage: "sha256:base", Fingerprint: stringsOf("a", 64)}
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-late", Force: true, RequestedAt: now}
	record := Record{ID: "late-create", OwnerID: "owner", Status: StateProvisioning, Lifecycle: lifecycle, CreatedAt: now, UpdatedAt: now}
	repository.records[record.ID] = record
	runtime := &lateWorkspaceRuntime{observed: appRuntime.Sandbox{ContainerID: "late-container", SessionID: record.ID, Role: appRuntime.RoleWorkspace, OperationID: lifecycle.Provision.OperationID, SpecFingerprint: lifecycle.Provision.Spec.Fingerprint, ImageID: lifecycle.Provision.Spec.BaseImage, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := NewController(context.Background(), 3, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.SetFacade(service)
	result, err := controller.DriveAccepted(context.Background(), record.ID)
	if err != nil || result.Status != StateDeleted {
		t.Fatalf("force delete = %+v, %v", result, err)
	}
	if runtime.deletes != 1 || len(runtime.deletedSandboxes) != 1 || runtime.deletedSandboxes[0].ContainerID != "late-container" {
		t.Fatalf("deleted sandboxes = %+v", runtime.deletedSandboxes)
	}
	if result.ContainerID != "late-container" {
		t.Fatalf("late external ID was not retained in tombstone: %+v", result)
	}
}

type blockingRecovery struct {
	entered chan struct{}
	release chan struct{}
}

func (r blockingRecovery) EnsureRecovered(ctx context.Context, _ Record, _ int64) error {
	close(r.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.release:
		return nil
	}
}

func TestControllerC15ReadyAdmissionWaitsForScopedResourceRecovery(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("recover", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.Provision.Spec.Fingerprint = strings.Repeat("a", 64)
	lifecycle.Provision.Spec.BaseImage = "image-id"
	lifecycle.OwnerGeneration = 4
	lifecycle.ResourcesRecoveredGeneration = 3
	lifecycle.NextAttemptAt = &now
	record := Record{ID: "recover", Status: StateReady, ContainerID: "workspace", RuntimeReachable: true, Lifecycle: lifecycle}
	actual := record.RuntimeIdentity()
	actual.RuntimeProtocol, actual.RuntimeContract = appRuntime.AgentProtocolV1, appRuntime.CurrentContractDigest()
	actual.Running = true
	runtime := &fakeRuntime{inspectSandbox: &actual}
	repository.records[record.ID] = record
	controller, err := NewController(context.Background(), 4, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), ControllerConfig{Workers: 1, QueueItems: 16, ScanPage: 8, ScanEvery: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	recovery := blockingRecovery{entered: make(chan struct{}), release: make(chan struct{})}
	controller.SetResourceRecovery(recovery)
	controller.Start()
	defer controller.Close()
	controller.Notify(record.ID)
	select {
	case <-recovery.entered:
	case <-time.After(time.Second):
		t.Fatal("scoped recovery was not attempted")
	}
	blocked, _ := repository.SessionByID(context.Background(), record.ID)
	if blocked.Lifecycle.ResourcesRecoveredGeneration == 4 {
		t.Fatal("public mutation admission opened before scoped recovery")
	}
	close(recovery.release)
	deadline := time.Now().Add(time.Second)
	for {
		updated, _ := repository.SessionByID(context.Background(), record.ID)
		if updated.Lifecycle.ResourcesRecoveredGeneration == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recovery generation was not published: %+v", updated.Lifecycle)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestControllerR14MissingReadyRuntimeIsFailedWithoutReplacement(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("lost", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.OwnerGeneration = 2
	lifecycle.NextAttemptAt = &now
	repository.records["lost"] = Record{ID: "lost", Status: StateReady, ContainerID: "gone", Lifecycle: lifecycle}
	runtime := &fakeRuntime{inspectErr: appRuntime.ErrSandboxContainerMissing}
	controller, err := NewController(context.Background(), 2, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.advance("lost"); err != nil {
		t.Fatal(err)
	}
	current, _ := repository.SessionByID(context.Background(), "lost")
	if current.Status != StateFailed || current.RuntimeReachable || runtime.creates != 0 {
		t.Fatalf("lost runtime was replaced: record=%+v creates=%d", current, runtime.creates)
	}
}

type readyLossRuntime struct {
	fakeRuntime
	openErr  error
	expected appRuntime.Sandbox
}

func (r *readyLossRuntime) OpenAgent(_ context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.expected = expected
	return nil, r.openErr
}

type recordingResourceRecovery struct {
	calls  int
	record Record
}

func (r *recordingResourceRecovery) EnsureRecovered(_ context.Context, record Record, _ int64) error {
	r.calls++
	r.record = record
	return nil
}

func TestControllerReadyRuntimeIncarnationLossIsDurableBeforeRecovery(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("ready-runtime-loss", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.Provision.Spec.Fingerprint = strings.Repeat("a", 64)
	lifecycle.Provision.Spec.BaseImage = "image-id"
	lifecycle.OwnerGeneration = 4
	lifecycle.ResourcesRecoveredGeneration = 4
	lifecycle.NextAttemptAt = &now
	record := Record{ID: "ready-runtime-loss", OwnerID: "owner", ContainerID: "workspace", Status: StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "accepted-runtime", RuntimeReachable: true, Lifecycle: lifecycle}
	repository.records[record.ID] = record
	runtime := &readyLossRuntime{openErr: appRuntime.ErrSandboxIdentityMismatch}
	runtime.inspectSandbox = &appRuntime.Sandbox{ContainerID: record.ContainerID, SessionID: record.ID, Role: appRuntime.RoleWorkspace, Running: true, OperationID: lifecycle.Provision.OperationID, SpecFingerprint: lifecycle.Provision.Spec.Fingerprint, ImageID: lifecycle.Provision.Spec.BaseImage, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
	controller, err := NewController(context.Background(), 4, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	recovery := &recordingResourceRecovery{}
	controller.SetResourceRecovery(recovery)

	if err := controller.advance(record.ID); err != nil {
		t.Fatal(err)
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Status != StateFailed || current.RuntimeReachable || current.Failure == "" || current.RuntimeIncarnation != "accepted-runtime" {
		t.Fatalf("runtime loss projection=%+v", current)
	}
	if runtime.expected.RuntimeIncarnation != "accepted-runtime" || runtime.creates != 0 || runtime.deletes != 0 {
		t.Fatalf("runtime identity/replacement expected=%+v creates=%d deletes=%d", runtime.expected, runtime.creates, runtime.deletes)
	}
	if recovery.calls != 0 || current.Lifecycle.RuntimeStoppedAt != nil || current.Lifecycle.ResourcesRecoveredGeneration != 0 {
		t.Fatalf("ownership conflict incorrectly discharged processes: calls=%d record=%+v", recovery.calls, current)
	}
}

func TestControllerReadyRuntimeTransientBridgeErrorKeepsSessionUsable(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("ready-runtime-transient", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.Provision.Spec.Fingerprint = strings.Repeat("b", 64)
	lifecycle.Provision.Spec.BaseImage = "image-id"
	lifecycle.OwnerGeneration = 2
	lifecycle.NextAttemptAt = &now
	record := Record{ID: "ready-runtime-transient", OwnerID: "owner", ContainerID: "workspace", Status: StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "accepted-runtime", RuntimeReachable: true, Lifecycle: lifecycle}
	repository.records[record.ID] = record
	runtime := &readyLossRuntime{openErr: errors.New("temporary bridge transport failure")}
	runtime.inspectSandbox = &appRuntime.Sandbox{ContainerID: record.ContainerID, SessionID: record.ID, Role: appRuntime.RoleWorkspace, Running: true, OperationID: lifecycle.Provision.OperationID, SpecFingerprint: lifecycle.Provision.Spec.Fingerprint, ImageID: lifecycle.Provision.Spec.BaseImage, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
	controller, err := NewController(context.Background(), 2, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	if err := controller.advance(record.ID); err == nil {
		t.Fatal("temporary bridge error was not returned")
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Status != StateReady || !current.RuntimeReachable || current.Failure != "" || current.Lifecycle.Retry.Attempts != 1 {
		t.Fatalf("transient bridge result=%+v", current)
	}
}

type forceBeforeRuntimeLossRepo struct {
	*sessionRepo
	once sync.Once
	now  time.Time
}

func (r *forceBeforeRuntimeLossRepo) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operationID string, patch LifecyclePatch, now time.Time) (Record, LifecycleWriteOutcome, error) {
	if patch.RuntimeReachable != nil && !*patch.RuntimeReachable {
		r.once.Do(func() {
			_, _ = r.sessionRepo.RequestSessionDeletion(ctx, id, "delete-newer-force", DeleteOptions{Force: true}, r.now)
		})
	}
	return r.sessionRepo.CommitSessionLifecycle(ctx, id, revision, generation, operationID, patch, now)
}

func TestControllerRuntimeLossCannotOverwriteNewerForceDelete(t *testing.T) {
	now := time.Now().UTC()
	base := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("loss-delete-race", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.OwnerGeneration = 3
	lifecycle.NextAttemptAt = &now
	record := Record{ID: "loss-delete-race", OwnerID: "owner", ContainerID: "workspace", Status: StateReady, RuntimeReachable: true, Lifecycle: lifecycle}
	base.records[record.ID] = record
	repository := &forceBeforeRuntimeLossRepo{sessionRepo: base, now: now.Add(time.Second)}
	runtime := &fakeRuntime{inspectErr: appRuntime.ErrSandboxContainerMissing}
	controller, err := NewController(context.Background(), 3, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	if err := controller.advance(record.ID); err != nil {
		t.Fatal(err)
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Lifecycle.PendingDelete == nil || current.Lifecycle.PendingDelete.OperationID != "delete-newer-force" || !current.Lifecycle.PendingDelete.Force {
		t.Fatalf("newer force intent was overwritten: %+v", current)
	}
	if current.Status != StateReady || !current.RuntimeReachable {
		t.Fatalf("stale runtime-loss projection committed over newer force intent: %+v", current)
	}
}

func TestControllerD02DeleteAndScanHaveOneDestructiveOwner(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("delete-owner", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.OwnerGeneration = 5
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-once", Force: true, RequestedAt: now}
	repository.records["delete-owner"] = Record{ID: "delete-owner", OwnerID: "owner", Status: StateReady, ContainerID: "workspace", Lifecycle: lifecycle}
	runtime := &blockingDeleteRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := NewController(context.Background(), 5, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), ControllerConfig{Workers: 4, QueueItems: 16, ScanPage: 8, ScanEvery: time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.SetFacade(service)
	prepared := make(chan struct{}, 1)
	controller.SetDeletionPreparation(func(ctx context.Context, ownerID, sessionID string) error {
		record, err := service.Get(ctx, ownerID, sessionID)
		if err != nil || record.Status != StateDeleting || record.ID != "delete-owner" {
			t.Errorf("deletion preparation received %+v, %v", record, err)
		}
		prepared <- struct{}{}
		return nil
	})
	controller.Start()
	defer controller.Close()
	controller.Notify("delete-owner")
	select {
	case <-runtime.entered:
	case <-time.After(time.Second):
		t.Fatal("delete did not start")
	}
	if record, err := service.Get(t.Context(), "owner", "delete-owner"); err != nil ||
		record.Status != StateDeleting || record.Lifecycle.Delete == nil || record.Lifecycle.Delete.Step != StepDeleteResources {
		t.Fatalf("runtime removal began without a durable deleting state: %+v, %v", record, err)
	}
	select {
	case <-prepared:
	default:
		t.Fatal("the runtime was deleted before conversation stop preparation")
	}
	for range 100 {
		controller.Notify("delete-owner")
	}
	if got := runtime.deleteCount(); got != 1 {
		t.Fatalf("concurrent delete calls=%d", got)
	}
	close(runtime.release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if record, completed, err := controller.Wait(ctx, "delete-owner", func(value Record) bool { return value.Status == StateDeleted }); err != nil || !completed || record.Status != StateDeleted {
		t.Fatalf("delete result=%+v completed=%v err=%v", record, completed, err)
	}
}

func TestSafeDeleteInspectionFailureReopensAdmission(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("inspect-failure", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-inspect-failure", RequestedAt: now}
	repository.records["inspect-failure"] = Record{ID: "inspect-failure", OwnerID: "owner", RepositoryID: "42", Status: StateReady, ContainerID: "workspace", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, Lifecycle: lifecycle}
	runtime := &admissionTestRuntime{}
	gateOpen := true
	runtime.onSend = func(value any) {
		encoded, _ := json.Marshal(value)
		var message map[string]any
		_ = json.Unmarshal(encoded, &message)
		kind, _ := message["type"].(string)
		runtime.reply = map[string]any{"type": kind + ".result", "request_id": message["request_id"]}
		switch kind {
		case "runtime.close_admission", "runtime.open_admission":
			gateOpen = kind == "runtime.open_admission"
			runtime.reply["admission_open"] = gateOpen
			runtime.reply["admission_revision"] = message["admission_revision"]
			runtime.reply["operation_id"] = message["operation_id"]
		case "execution.start", "execution.subscribe":
			runtime.reply["execution"] = map[string]any{"id": message["execution_id"], "status": "failed", "output_complete": true, "exit_code": 128, "runtime_incarnation": "incarnation"}
			runtime.reply["output"] = map[string]any{"chunks": []any{}, "has_more": false}
		}
	}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	controller.SetFacade(service)
	defer controller.Close()
	controller.SetDeletionPreparation(func(context.Context, string, string) error {
		t.Error("conversation stop was prepared for a rejected deletion")
		return nil
	})
	result, err := controller.DriveAccepted(context.Background(), "inspect-failure")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateReady || !gateOpen || result.Lifecycle.LastDeleteResult == nil || result.Lifecycle.LastDeleteResult.Reason != "inspection_failed" {
		t.Fatalf("inspection failure result=%+v gate_open=%v", result, gateOpen)
	}
}

func TestDeletionProceedsWhenConversationPreparationFails(t *testing.T) {
	for _, preparationErr := range []error{errors.New("conversation store unavailable"), context.DeadlineExceeded} {
		t.Run(preparationErr.Error(), func(t *testing.T) {
			now := time.Now().UTC()
			lifecycle := NewLifecycle("sandbox", now)
			lifecycle.Provision.Step = StepComplete
			lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-sandbox", Force: true, RequestedAt: now}
			repository := &sessionRepo{records: map[string]Record{"sandbox": {
				ID: "sandbox", OwnerID: "owner", Status: StateReady, ContainerID: "workspace", Lifecycle: lifecycle,
			}}}
			runtime := &fakeRuntime{}
			service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
			if err != nil {
				t.Fatal(err)
			}
			controller, err := service.lifecycleController()
			if err != nil {
				t.Fatal(err)
			}
			defer controller.Close()
			attempts := 0
			controller.SetDeletionPreparation(func(context.Context, string, string) error {
				attempts++
				return preparationErr
			})
			result, err := controller.DriveAccepted(t.Context(), "sandbox")
			if err != nil || result.Status != StateDeleted || runtime.deletes != 1 || attempts != 1 {
				t.Fatalf("status=%s, error=%v, runtime deletes=%d, preparation calls=%d", result.Status, err, runtime.deletes, attempts)
			}
		})
	}
}

func TestDeletionRetryPersistsDeletingBeforeRuntimeRemoval(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("sandbox", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.Delete = &DeleteLifecycle{OperationID: "delete-sandbox", Force: true, RequestedAt: now, Step: StepDeleteResources}
	lifecycle.LastDeleteResult = &DeleteResult{OperationID: "delete-sandbox", Outcome: "failed"}
	repository := &sessionRepo{records: map[string]Record{"sandbox": {
		ID: "sandbox", OwnerID: "owner", Status: StateFailed, ContainerID: "workspace", Lifecycle: lifecycle,
	}}}
	runtime := &fakeRuntime{}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := service.lifecycleController()
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	controller.SetDeletionPreparation(func(ctx context.Context, ownerID, id string) error {
		record, err := service.Get(ctx, ownerID, id)
		if err != nil || record.Status != StateDeleting || record.Lifecycle.LastDeleteResult != nil || runtime.deletes != 0 {
			t.Errorf("retry was not durable before runtime removal: %+v, %v", record, err)
		}
		return nil
	})
	result, err := controller.DriveAccepted(t.Context(), "sandbox")
	if err != nil || result.Status != StateDeleted || runtime.deletes != 1 {
		t.Fatalf("status=%s, error=%v, runtime deletes=%d", result.Status, err, runtime.deletes)
	}
}

type missingInitializerRuntime struct{ fakeRuntime }

func (*missingInitializerRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, appRuntime.ErrSandboxContainerMissing
}

func TestLostInitializerRuntimeFailsWithoutRedispatch(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("lost-initializer", now)
	lifecycle.Provision.Step = StepVerifyPreparation
	lifecycle.Provision.Spec.Preparation = PreparationPlan{ExecutionID: "pandbox-init-lost", TargetIncarnation: "old-runtime"}
	repository.records["lost-initializer"] = Record{ID: "lost-initializer", OwnerID: "owner", ContainerID: "workspace", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &missingInitializerRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	controller.SetFacade(service)
	defer controller.Close()
	result, err := controller.DriveAccepted(context.Background(), "lost-initializer")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateFailed || result.Lifecycle.Retry.Attempts != 0 {
		t.Fatalf("lost initializer result=%+v", result)
	}
}

func TestFinalRuntimeLossFailsProvisioning(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("lost-final-runtime", now)
	lifecycle.Provision.Step = StepVerifyRuntime
	lifecycle.Provision.Spec.Preparation = PreparationPlan{ExecutionID: "pandbox-init-lost", TargetIncarnation: "old-runtime", ResultConfirmed: true}
	repository.records["lost-final-runtime"] = Record{ID: "lost-final-runtime", OwnerID: "owner", ContainerID: "workspace", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &missingInitializerRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()

	result, err := controller.DriveAccepted(context.Background(), "lost-final-runtime")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateFailed || result.Lifecycle.Retry.Attempts != 0 {
		t.Fatalf("final runtime loss result=%+v", result)
	}
}

type finalIncarnationRuntime struct {
	admissionTestRuntime
	expected appRuntime.Sandbox
}

func (r *finalIncarnationRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.expected = expected
	if expected.RuntimeIncarnation != "incarnation" {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return r.admissionTestRuntime.OpenAgent(ctx, expected)
}

func TestFinalRuntimeVerificationKeepsInitializerIncarnation(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("changed-final-runtime", now)
	lifecycle.Provision.Step = StepVerifyRuntime
	lifecycle.Provision.Spec.Preparation = PreparationPlan{ExecutionID: "pandbox-init-changed", TargetIncarnation: "old-runtime", ResultConfirmed: true}
	repository.records["changed-final-runtime"] = Record{ID: "changed-final-runtime", OwnerID: "owner", ContainerID: "workspace", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &finalIncarnationRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()

	result, err := controller.DriveAccepted(context.Background(), "changed-final-runtime")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.expected.RuntimeIncarnation != "old-runtime" || result.Status != StateFailed {
		t.Fatalf("expected identity=%+v result=%+v", runtime.expected, result)
	}
}

func TestAcceptedForceDeleteSkipsFailedAdmissionReopen(t *testing.T) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("force-reopen", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.Delete = &DeleteLifecycle{OperationID: "delete-force-reopen", Step: StepReopenAdmission, AdmissionRevision: 7, Force: true}
	lifecycle.LastDeleteResult = &DeleteResult{OperationID: "delete-force-reopen", Outcome: "rejected", Reason: "inspection_failed"}
	repository.records["force-reopen"] = Record{ID: "force-reopen", OwnerID: "owner", ContainerID: "workspace", Status: StateCheckingClose, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", Lifecycle: lifecycle}
	runtime := &missingInitializerRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()

	result, err := controller.DriveAccepted(context.Background(), "force-reopen")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateDeleted || runtime.deletes != 1 {
		t.Fatalf("force delete result=%+v deletes=%d", result, runtime.deletes)
	}
}

func TestSafeDeleteReopensAdmissionBeforeCapacityDependentInspection(t *testing.T) {
	testBusyDeletion(t, "", "executions", []map[string]any{{"status": "running"}})
}

func TestCheckedDeletionNeverOverridesActiveWork(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"executions", []map[string]any{{"status": "running"}}},
		{"terminals", []map[string]any{{"status": "running"}}},
		{"active_file_writes", 1},
	} {
		t.Run(tc.field, func(t *testing.T) { testBusyDeletion(t, "checked", tc.field, tc.value) })
	}
}

func testBusyDeletion(t *testing.T, check, field string, value any) {
	now := time.Now().UTC()
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("busy-close", now)
	lifecycle.Provision.Step = StepComplete
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-busy-close", RequestedAt: now, CheckID: check}
	repository.records["busy-close"] = Record{ID: "busy-close", OwnerID: "owner", Status: StateReady, ContainerID: "workspace", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, Lifecycle: lifecycle}
	runtime := &admissionTestRuntime{}
	gateOpen := true
	runtime.onSend = func(request any) {
		encoded, _ := json.Marshal(request)
		var message map[string]any
		_ = json.Unmarshal(encoded, &message)
		requestID := message["request_id"]
		switch message["type"] {
		case "runtime.close_admission":
			gateOpen = false
			runtime.reply = map[string]any{"type": "runtime.close_admission.result", "request_id": requestID, "admission_open": false, "admission_revision": message["admission_revision"], "operation_id": message["operation_id"]}
		case "runtime.inspect":
			runtime.reply = map[string]any{"type": "runtime.inspect.result", "request_id": requestID, field: value}
		case "runtime.open_admission":
			gateOpen = true
			runtime.reply = map[string]any{"type": "runtime.open_admission.result", "request_id": requestID, "admission_open": true, "admission_revision": message["admission_revision"], "operation_id": message["operation_id"]}
		}
	}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := NewController(context.Background(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	controller.SetFacade(service)
	result, err := controller.DriveAccepted(context.Background(), "busy-close")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StateReady || !gateOpen || result.Lifecycle.LastDeleteResult == nil || result.Lifecycle.LastDeleteResult.Reason != "sandbox_busy" {
		t.Fatalf("busy safe delete result=%+v gate_open=%v", result, gateOpen)
	}
}

type tombstoneRuntime struct {
	fakeRuntime
	mu       sync.Mutex
	observed *appRuntime.Sandbox
}

func (r *tombstoneRuntime) ObserveWorkspace(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.observed == nil {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending, Reason: "workspace not found"}, nil
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: *r.observed}, nil
}

func TestControllerD08DeletedTombstoneRemovesLateCreateResult(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("late-after-delete", now)
	lifecycle.Provision.Spec = FrozenProvisionSpec{BaseImage: "sha256:base", Fingerprint: stringsOf("b", 64)}
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-late-after", Force: true, RequestedAt: now}
	repository.records["late-after-delete"] = Record{ID: "late-after-delete", OwnerID: "owner", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &tombstoneRuntime{}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := NewController(context.Background(), 2, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.now = func() time.Time { return clock }
	controller.SetFacade(service)
	deleted, err := controller.DriveAccepted(context.Background(), "late-after-delete")
	if err != nil || deleted.Status != StateDeleted || deleted.Lifecycle.NextAttemptAt == nil {
		t.Fatalf("initial tombstone = %+v, %v", deleted, err)
	}
	runtime.mu.Lock()
	runtime.observed = &appRuntime.Sandbox{ContainerID: "late", SessionID: deleted.ID, Role: appRuntime.RoleWorkspace, OperationID: lifecycle.Provision.OperationID, SpecFingerprint: lifecycle.Provision.Spec.Fingerprint, ImageID: lifecycle.Provision.Spec.BaseImage, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
	runtime.mu.Unlock()
	clock = clock.Add(61 * time.Second)
	if err := controller.advance(deleted.ID); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 1 || len(runtime.deletedSandboxes) != 1 || runtime.deletedSandboxes[0].ContainerID != "late" {
		t.Fatalf("late workspace was not removed: %+v", runtime.deletedSandboxes)
	}
	current, _ := repository.SessionByID(context.Background(), deleted.ID)
	if current.Status != StateDeleted {
		t.Fatalf("late create revived tombstone: %+v", current)
	}
}

func TestControllerD08TombstoneSurvivesNegativeObservationBeforeLateCreate(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	lifecycle := NewLifecycle("late-after-negative", now)
	lifecycle.Provision.Spec = FrozenProvisionSpec{BaseImage: "sha256:base", Fingerprint: stringsOf("c", 64)}
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-late-after-negative", Force: true, RequestedAt: now}
	repository.records["late-after-negative"] = Record{ID: "late-after-negative", OwnerID: "owner", Status: StateProvisioning, Lifecycle: lifecycle}
	runtime := &tombstoneRuntime{}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := NewController(context.Background(), 2, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.now = func() time.Time { return clock }
	controller.SetFacade(service)
	deleted, err := controller.DriveAccepted(context.Background(), "late-after-negative")
	if err != nil || deleted.Status != StateDeleted || deleted.Lifecycle.NextAttemptAt == nil {
		t.Fatalf("initial tombstone = %+v, %v", deleted, err)
	}
	clock = clock.Add(61 * time.Second)
	if err := controller.advance(deleted.ID); err != nil {
		t.Fatal(err)
	}
	afterNegative, _ := repository.SessionByID(context.Background(), deleted.ID)
	if afterNegative.Lifecycle.NextAttemptAt == nil {
		t.Fatal("negative observation discarded the durable tombstone watch")
	}
	runtime.mu.Lock()
	runtime.observed = &appRuntime.Sandbox{ContainerID: "very-late", SessionID: deleted.ID, Role: appRuntime.RoleWorkspace, OperationID: lifecycle.Provision.OperationID, SpecFingerprint: lifecycle.Provision.Spec.Fingerprint, ImageID: lifecycle.Provision.Spec.BaseImage, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
	runtime.mu.Unlock()
	clock = afterNegative.Lifecycle.NextAttemptAt.Add(time.Second)
	if err := controller.advance(deleted.ID); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 1 || runtime.deletedSandboxes[0].ContainerID != "very-late" {
		t.Fatalf("very late workspace was not removed: %+v", runtime.deletedSandboxes)
	}
}

func TestCloneProcessProfilePreservesEmptyGroupsArray(t *testing.T) {
	profile := appRuntime.ProcessProfile{Groups: []uint32{}}
	cloned := cloneProcessProfile(profile)
	if cloned.Groups == nil {
		t.Fatal("cloneProcessProfile() changed an empty group list to nil")
	}
}

func stringsOf(value string, count int) string {
	result := ""
	for range count {
		result += value
	}
	return result
}

func TestControllerStoppedRuntimeCommitsProofBeforeChildRecovery(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			now := time.Now().UTC()
			l := NewLifecycle("stopped", now)
			l.Provision.Spec.Fingerprint = strings.Repeat("b", 64)
			l.Provision.Spec.BaseImage = "image-id"
			l.Provision.Step = StepComplete
			record := Record{ID: "stopped", ContainerID: "workspace", Status: StateReady, RuntimeReachable: true, FirstReadyAt: &now, Lifecycle: l}
			actual := record.RuntimeIdentity()
			actual.RuntimeProtocol, actual.RuntimeContract = appRuntime.AgentProtocolV1, appRuntime.CurrentContractDigest()
			actual.Running = false
			rt := &fakeRuntime{inspectSandbox: &actual}
			if missing {
				rt.inspectErr = appRuntime.ErrSandboxContainerMissing
			}
			repo := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
			c, err := NewController(t.Context(), 1, repo, rt, rt, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			recovery := &recordingResourceRecovery{}
			c.SetResourceRecovery(recovery)
			if err = c.advance(record.ID); err != nil {
				t.Fatal(err)
			}
			current, _ := repo.SessionByID(t.Context(), record.ID)
			if recovery.calls != 1 || recovery.record.Lifecycle.RuntimeStoppedAt == nil || recovery.record.PendingWorkspaceCleanup() || current.Lifecycle.RuntimeStoppedAt == nil || current.Lifecycle.ResourcesRecoveredGeneration != 1 {
				t.Fatalf("stop proof/recovery=%+v current=%+v", recovery, current)
			}
		})
	}
}

type cleanupInspectRuntime struct {
	fakeRuntime
	inspects int
}

func (r *cleanupInspectRuntime) Inspect(ctx context.Context, id string) (appRuntime.Sandbox, error) {
	r.inspects++
	return r.fakeRuntime.Inspect(ctx, id)
}

func TestFailedProvisioningKeepsOriginalFailureAfterCleanup(t *testing.T) {
	lifecycle := NewLifecycle("initialization", time.Now().UTC())
	lifecycle.Provision.Step = StepVerifyPreparation
	lifecycle.OwnerGeneration = 1
	const original = "Could not verify repository."
	record := Record{ID: "initialization", OwnerID: "owner", ContainerID: "removed-workspace", Status: StateProvisioning, Lifecycle: lifecycle}
	repo := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
	runtime := &cleanupInspectRuntime{}
	controller, err := NewController(t.Context(), 1, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	events := &lifecycleEvents{}
	controller.SetObserver(events)
	clock := time.Now().UTC()
	controller.now = func() time.Time { return clock }
	if err := controller.fail(record, lifecycle.Provision.OperationID, original); err != nil {
		t.Fatal(err)
	}
	if !repo.records[record.ID].CleanupPending {
		t.Fatal("expected cleanup after provisioning failed")
	}
	advance := func() Record {
		t.Helper()
		clock = clock.Add(2 * time.Second)
		if err := controller.advance(record.ID); err != nil {
			t.Fatal(err)
		}
		return repo.records[record.ID]
	}
	for i := 0; i < 10 && repo.records[record.ID].CleanupPending; i++ {
		advance()
	}
	if !repo.records[record.ID].failedProvisioningSettled() {
		t.Fatal("failed provisioning did not settle after cleanup")
	}
	if runtime.deletes != 1 {
		t.Fatalf("expected one cleanup, got %d", runtime.deletes)
	}
	inspects := runtime.inspects
	for _, generation := range []int64{1, 2} {
		controller.generation = generation
		got := advance()
		if runtime.inspects != inspects || events.action("runtime_lost") != nil || got.Lifecycle.OwnerGeneration != generation {
			t.Fatalf("generation %d revisited the removed workspace", generation)
		}
		if got.Failure != original || !got.failedProvisioningSettled() || got.Lifecycle.Provision.FailedStep != StepVerifyPreparation {
			t.Fatalf("generation %d replaced failure: %q step=%s", generation, got.Failure, got.Lifecycle.Provision.FailedStep)
		}
	}
	// After the restart claim the owner deletes the settled sandbox. The
	// accepted intent is recorded as service.Delete records it, without its
	// synchronous drive, so every stage before the tombstone is observed: each
	// keeps the original setup failure. The tombstone clears the message as
	// for every deletion and keeps the failed step.
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	service.now = controller.now
	if err := service.SetController(controller); err != nil {
		t.Fatal(err)
	}
	removals := runtime.deletes
	operationID, err := service.requestDeletion(t.Context(), repo.records[record.ID], DeleteOptions{Force: true})
	if err != nil || operationID == "" {
		t.Fatalf("delete intent: %q, %v", operationID, err)
	}
	deleted := repo.records[record.ID]
	stages, steps := 0, map[LifecycleStep]bool{}
	for deleted.Status != StateDeleted {
		if stages == 10 {
			t.Fatalf("delete did not finish after %d stages: status=%s cursor=%+v", stages, deleted.Status, deleted.Lifecycle.Delete)
		}
		if deleted.Failure != original || events.action("runtime_lost") != nil ||
			(deleted.Lifecycle.PendingDelete == nil && deleted.Lifecycle.Delete == nil) {
			t.Fatalf("delete stage %d: failure %q status=%s pending=%+v cursor=%+v", stages, deleted.Failure, deleted.Status, deleted.Lifecycle.PendingDelete, deleted.Lifecycle.Delete)
		}
		if deleted.Lifecycle.Delete != nil {
			steps[deleted.Lifecycle.Delete.Step] = true
		}
		stages++
		deleted = advance()
	}
	// The accepted intent, then the removal and its confirmation.
	if stages != 3 || !steps[StepDeleteResources] || !steps[StepConfirmDeleted] {
		t.Fatalf("observed %d stage(s) before the tombstone with steps %v", stages, steps)
	}
	result := deleted.Lifecycle.LastDeleteResult
	if deleted.CleanupPending || deleted.Lifecycle.Delete != nil || result == nil || result.Outcome != "deleted" || result.OperationID != operationID {
		t.Fatalf("delete did not finish: cleanup=%v cursor=%+v result=%+v", deleted.CleanupPending, deleted.Lifecycle.Delete, result)
	}
	if deleted.Failure != "" || deleted.Lifecycle.Provision.FailedStep != StepVerifyPreparation || events.action("runtime_lost") != nil {
		t.Fatalf("tombstone: failure %q step=%s runtime_lost=%v", deleted.Failure, deleted.Lifecycle.Provision.FailedStep, events.action("runtime_lost") != nil)
	}
	// The deletion itself removed the workspace once more, idempotently.
	if runtime.deletes != removals+1 {
		t.Fatalf("delete did not remove the workspace: removals %d -> %d", removals, runtime.deletes)
	}
}
