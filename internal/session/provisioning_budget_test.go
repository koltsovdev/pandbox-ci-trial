package session

import (
	"context"
	"errors"
	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"io"
	"log/slog"
	"testing"
	"time"
)

type budgetRuntime struct {
	fakeRuntime
	appRuntime.ServiceResourceRuntime
	repository                         *sessionRepo
	networkErr, volumeErr              error
	networkCalls, volumeCalls, cleaned int
	observeCalls                       int
	observeErr                         error
	network                            bool
	ready                              bool
	uncertain                          bool
}

func (r *budgetRuntime) EnsureImage(context.Context, string, string) (string, error) {
	return "sha256:fixture", nil
}
func (r *budgetRuntime) EnsureServiceNetwork(_ context.Context, id, op, fp string) (appRuntime.ProvisioningResult, error) {
	r.networkCalls++
	if p := r.repository.records[id].Lifecycle.Provision; p.DispatchAttempts < 1 || !p.ResourcesMayExist {
		panic("side effect without durable dispatch marker")
	}
	if r.networkErr != nil {
		reason := appRuntime.ProvisioningReason(r.networkErr)
		var fault *appRuntime.ProvisioningFault
		retryAfter := time.Duration(0)
		if errors.As(r.networkErr, &fault) {
			retryAfter = fault.RetryAfter
		}
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeNotDispatched, Reason: reason}, &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: reason, Cause: r.networkErr, RetryAfter: retryAfter}
	}
	r.network = true
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}
func (r *budgetRuntime) EnsureServiceVolume(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	r.volumeCalls++
	if r.volumeErr != nil {
		reason := appRuntime.ProvisioningReason(r.volumeErr)
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeNotDispatched, Reason: reason}, &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: reason, Cause: r.volumeErr}
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}
func (r *budgetRuntime) EnsureServiceContainer(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: "mongo"}}, nil
}
func (r *budgetRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	outcome := appRuntime.OutcomePending
	if r.ready {
		outcome = appRuntime.OutcomeConfirmed
	}
	return appRuntime.ProvisioningResult{Outcome: outcome}, nil
}
func (r *budgetRuntime) ObserveServiceResource(context.Context, appRuntime.ServiceResourceSpec, string) (appRuntime.ProvisioningResult, error) {
	r.observeCalls++
	if r.observeErr != nil {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown, Reason: "observation_unavailable"}, r.observeErr
	}
	outcome := appRuntime.OutcomePending
	if !r.uncertain && r.network {
		outcome = appRuntime.OutcomeConfirmed
	}
	return appRuntime.ProvisioningResult{Outcome: outcome}, nil
}
func (r *budgetRuntime) ObserveWorkspace(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending}, nil
}
func (r *budgetRuntime) DeleteServiceContainer(context.Context, appRuntime.ServiceResourceSpec) error {
	return nil
}
func (r *budgetRuntime) DeleteServiceVolume(context.Context, appRuntime.ServiceResourceSpec) error {
	return nil
}
func (r *budgetRuntime) DeleteServiceNetwork(context.Context, string, string, string) error {
	if r.network {
		r.cleaned++
		r.network = false
	}
	return nil
}
func budgetFixture(t *testing.T) (*Controller, *sessionRepo, *budgetRuntime, *time.Time) {
	t.Helper()
	now := time.Now().UTC()
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &budgetRuntime{repository: repo, ready: true}
	controller, err := NewController(context.Background(), 1, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller.now = func() time.Time { return now }
	controller.jitter = func(d time.Duration, _ string, _ int) time.Duration { return d }
	record := Record{ID: "budget", Status: StateProvisioning, Lifecycle: NewLifecycle("budget", now)}
	record.Lifecycle.OwnerGeneration = 1
	record.Lifecycle.Provision.Step = StepEnsureServiceNetwork
	record.Lifecycle.Provision.Spec = FrozenProvisionSpec{Fingerprint: "frozen", BaseImage: "image", Environment: &environment.Resolution{Services: []environment.Service{{ID: "mongo", Image: "mongo@sha256:fixture", PlatformDigest: "sha256:fixture"}}}, ServiceSteps: []FrozenServiceStep{{ID: "mongo"}}}
	record.Environment = record.Lifecycle.Provision.Spec.Environment
	repo.records[record.ID] = record
	return controller, repo, runtime, &now
}

type lostDispatchAckRepo struct {
	*sessionRepo
	loseMarkerAck bool
	loseProofAck  bool
	failNextRead  bool
}

func (r *lostDispatchAckRepo) SessionByID(ctx context.Context, id string) (Record, error) {
	if r.failNextRead {
		r.failNextRead = false
		return Record{}, errors.New("injected lifecycle readback failure")
	}
	return r.sessionRepo.SessionByID(ctx, id)
}

func (r *lostDispatchAckRepo) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operationID string, patch LifecyclePatch, now time.Time) (Record, LifecycleWriteOutcome, error) {
	updated, outcome, err := r.sessionRepo.CommitSessionLifecycle(ctx, id, revision, generation, operationID, patch, now)
	if err != nil || outcome != LifecycleApplied {
		return updated, outcome, err
	}
	marker := patch.Lifecycle.Provision.UncertainStep != "" && patch.Lifecycle.Provision.NoDispatchProof == nil
	proof := patch.Lifecycle.Provision.NoDispatchProof != nil
	if marker && r.loseMarkerAck {
		r.loseMarkerAck = false
		r.failNextRead = true
		return Record{}, "", errors.New("injected lost dispatch marker acknowledgement")
	}
	if proof && r.loseProofAck {
		r.loseProofAck = false
		r.failNextRead = true
		return Record{}, "", errors.New("injected lost no-dispatch proof acknowledgement")
	}
	return updated, outcome, nil
}

func TestDispatchMarkerLostAckAndReadbackKeepsLiveNoDispatchProof(t *testing.T) {
	c, repo, runtime, _ := budgetFixture(t)
	faults := &lostDispatchAckRepo{sessionRepo: repo, loseMarkerAck: true, loseProofAck: true}
	c.repository = faults

	if err := c.advance("budget"); err == nil {
		t.Fatal("injected marker and readback failure was not observed")
	}
	current := repo.records["budget"]
	if current.Lifecycle.Provision.UncertainStep != StepEnsureServiceNetwork || runtime.networkCalls != 0 {
		t.Fatalf("unconfirmed marker state=%+v provider calls=%d", current.Lifecycle.Provision, runtime.networkCalls)
	}

	if err := c.advance("budget"); err == nil {
		t.Fatal("injected proof acknowledgement loss was not observed")
	}
	current = repo.records["budget"]
	proof := current.Lifecycle.Provision.NoDispatchProof
	if current.Lifecycle.Provision.UncertainStep != "" || proof == nil || proof.Attempt != 1 || proof.Step != StepEnsureServiceNetwork || proof.OwnerGeneration != 1 || runtime.networkCalls != 0 {
		t.Fatalf("durable proof=%+v uncertain=%q provider calls=%d", proof, current.Lifecycle.Provision.UncertainStep, runtime.networkCalls)
	}

	// The executor still holds the exact proof after the lost proof ACK. Its
	// read-back resolves ownership before any later pass may invoke Docker.
	if err := c.advance("budget"); err == nil {
		t.Fatal("injected failed proof read-back was not observed")
	}
	if err := c.advance("budget"); err != nil {
		t.Fatal(err)
	}
	if runtime.networkCalls != 0 {
		t.Fatalf("provider called while resolving a durable proof: %d", runtime.networkCalls)
	}
	if err := c.advance("budget"); err != nil {
		t.Fatal(err)
	}
	if runtime.networkCalls != 1 || !repo.records["budget"].Lifecycle.Provision.ServiceNetworkConfirmed {
		t.Fatalf("same accepted operation did not safely progress: calls=%d lifecycle=%+v", runtime.networkCalls, repo.records["budget"].Lifecycle.Provision)
	}
}

func TestNoDispatchProofFromOldGenerationCannotPublish(t *testing.T) {
	c, repo, runtime, _ := budgetFixture(t)
	proof := ProvisioningNoDispatchProof{OperationID: repo.records["budget"].Lifecycle.Provision.OperationID, Step: StepEnsureServiceNetwork, Attempt: 1, OwnerGeneration: 1, ProvenAt: time.Now().UTC()}
	c.rememberNoDispatchProof("budget", proof)
	record := repo.records["budget"]
	record.Lifecycle.OwnerGeneration = 2
	record.Lifecycle.Provision.DispatchAttempts = 1
	record.Lifecycle.Provision.UncertainStep = StepEnsureServiceNetwork
	repo.records[record.ID] = record

	if resolved, err := c.resolvePendingNoDispatchProof("budget"); err != nil || resolved {
		t.Fatalf("stale proof resolved=%v err=%v", resolved, err)
	}
	if repo.records["budget"].Lifecycle.Provision.UncertainStep != StepEnsureServiceNetwork || runtime.networkCalls != 0 {
		t.Fatal("stale generation discharged a current dispatch obligation")
	}
}

func TestRestartCannotInventNoDispatchFromMissingResourceObservation(t *testing.T) {
	c, repo, runtime, now := budgetFixture(t)
	runtime.uncertain = true
	record := repo.records["budget"]
	record.Lifecycle.Provision.DispatchAttempts = 1
	record.Lifecycle.Provision.ResourcesMayExist = true
	record.Lifecycle.Provision.UncertainStep = StepEnsureServiceNetwork
	repo.records[record.ID] = record

	for generation := int64(2); generation <= 3; generation++ {
		replacement, err := NewController(context.Background(), generation, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		replacement.now = c.now
		replacement.jitter = c.jitter
		if err := replacement.advance("budget"); err != nil {
			t.Fatal(err)
		}
		current := repo.records["budget"]
		if current.Lifecycle.Provision.UncertainStep != StepEnsureServiceNetwork || current.Status != StateProvisioning || runtime.networkCalls != 0 {
			t.Fatalf("generation %d discharged unknown dispatch: %+v calls=%d", generation, current.Lifecycle.Provision, runtime.networkCalls)
		}
		*now = *current.Lifecycle.NextAttemptAt
		c = replacement
	}
}

func TestRestartResumesOnlyAfterDurableNoDispatchProof(t *testing.T) {
	c, repo, runtime, _ := budgetFixture(t)
	record := repo.records["budget"]
	record.Lifecycle.Provision.DispatchAttempts = 1
	record.Lifecycle.Provision.ResourcesMayExist = true
	record.Lifecycle.Provision.NoDispatchProof = &ProvisioningNoDispatchProof{
		OperationID:     record.Lifecycle.Provision.OperationID,
		Step:            StepEnsureServiceNetwork,
		Attempt:         1,
		OwnerGeneration: 1,
		ProvenAt:        c.now().UTC(),
	}
	repo.records[record.ID] = record

	replacement, err := NewController(context.Background(), 2, repo, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	replacement.now = c.now
	replacement.jitter = c.jitter
	if err := replacement.advance(record.ID); err != nil {
		t.Fatal(err)
	}
	current := repo.records[record.ID]
	if runtime.networkCalls != 1 || !current.Lifecycle.Provision.ServiceNetworkConfirmed || current.Lifecycle.Provision.Step != StepEnsureServiceImage {
		t.Fatalf("durable no-dispatch proof did not authorize one resumed call: calls=%d lifecycle=%+v", runtime.networkCalls, current.Lifecycle.Provision)
	}
}

func TestObservationFailureCannotClearCleanupUncertainty(t *testing.T) {
	c, repo, runtime, now := budgetFixture(t)
	runtime.uncertain = true
	runtime.observeErr = context.DeadlineExceeded
	record := repo.records["budget"]
	record.Status = StateDeleting
	record.CleanupPending = true
	record.Lifecycle.Provision.UncertainStep = StepEnsureServiceNetwork
	record.Lifecycle.Provision.ResourcesMayExist = true
	record.Lifecycle.Delete = &DeleteLifecycle{OperationID: "delete-budget", Force: true, Step: StepDeleteResources}
	slot := 1
	record.NamespaceSlot = &slot
	repo.records[record.ID] = record

	if err := c.deleteResources(record); err == nil {
		t.Fatal("raw observation deadline was not scheduled for retry")
	}
	blocked := repo.records[record.ID]
	if blocked.Lifecycle.Provision.UncertainStep != StepEnsureServiceNetwork || !blocked.CleanupPending || blocked.NamespaceSlot == nil {
		t.Fatalf("read failure discharged cleanup debt: %+v", blocked)
	}

	runtime.observeErr = nil
	*now = *blocked.Lifecycle.NextAttemptAt
	if err := c.deleteResources(blocked); err != nil {
		t.Fatal(err)
	}
	blocked = repo.records[record.ID]
	if blocked.Lifecycle.Provision.UncertainStep != StepEnsureServiceNetwork || !blocked.CleanupPending || blocked.NamespaceSlot == nil {
		t.Fatalf("negative inspection discharged cleanup debt: %+v", blocked)
	}

	runtime.uncertain = false
	runtime.network = true
	*now = *blocked.Lifecycle.NextAttemptAt
	for range 8 {
		if runtime.cleaned != 0 {
			break
		}
		if err := c.deleteResources(repo.records[record.ID]); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.network || runtime.cleaned != 1 || repo.records[record.ID].Lifecycle.Provision.UncertainStep != "" {
		t.Fatalf("confirmed late resource cleanup failed: network=%v cleaned=%d lifecycle=%+v", runtime.network, runtime.cleaned, repo.records[record.ID].Lifecycle.Provision)
	}
}
func TestProvisioningPermissionDeniedIsTerminal(t *testing.T) {
	c, repo, r, now := budgetFixture(t)
	r.networkErr = errdefs.ErrPermissionDenied
	record, err := c.DriveAccepted(context.Background(), "budget")
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StateFailed || record.Lifecycle.Retry.Reason != "permission_denied" || r.networkCalls != 1 {
		t.Fatalf("record=%+v calls=%d", record, r.networkCalls)
	}
	*now = now.Add(30 * time.Second)
	_, _ = c.DriveAccepted(context.Background(), "budget")
	if r.networkCalls != 1 || repo.records["budget"].Status != StateFailed {
		t.Fatal("forbidden operation automatically retried")
	}
}
func TestProvisioningBudgetSurvivesRestart(t *testing.T) {
	c, repo, r, now := budgetFixture(t)
	r.networkErr = errdefs.ErrUnavailable
	deadline := repo.records["budget"].Lifecycle.Provision.Deadline
	for n := 1; n <= 3; n++ {
		record, err := c.DriveAccepted(context.Background(), "budget")
		if err != nil {
			t.Fatal(err)
		}
		if !record.Lifecycle.Provision.Deadline.Equal(deadline) || r.networkCalls != n {
			t.Fatalf("attempt reset: %+v", record.Lifecycle)
		}
		if n < 3 {
			*now = *record.Lifecycle.NextAttemptAt
			replacement, err := NewController(context.Background(), int64(n+1), repo, r, r, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			replacement.now = c.now
			replacement.jitter = c.jitter
			c = replacement
		}
	}
	if repo.records["budget"].Status != StateFailed || r.networkCalls != 3 {
		t.Fatal("finite attempt budget not enforced")
	}
}
func TestProvisioningPartialServicesCleanupWithoutWorkspace(t *testing.T) {
	c, repo, r, now := budgetFixture(t)
	r.volumeErr = errdefs.ErrPermissionDenied
	record, err := c.DriveAccepted(context.Background(), "budget")
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StateFailed || record.ContainerID != "" || !record.CleanupPending || !r.network {
		t.Fatal("partial resource debt lost")
	}
	*now = *record.Lifecycle.NextAttemptAt
	for range 12 {
		record = repo.records["budget"]
		_ = c.advance(record.ID)
	}
	record = repo.records["budget"]
	if record.Status != StateFailed || record.CleanupPending || r.network || r.cleaned != 1 {
		t.Fatalf("cleanup=%+v calls=%d", record, r.cleaned)
	}
	if record.Lifecycle.NextAttemptAt != nil {
		t.Fatal("completed failed-creation cleanup remained in observation scan")
	}
	originalFailure := record.Failure
	*now = now.Add(2 * time.Minute)
	_ = c.advance(record.ID)
	if repo.records[record.ID].Failure != originalFailure || repo.records[record.ID].CleanupPending {
		t.Fatal("finished cleanup overwrote the original terminal outcome")
	}
}

// An unready service has its own bound. Past it, that service alone is
// settled as failed, still not Ready, and the sandbox goes on.
func TestProvisioningHealthHasIndependentDeadline(t *testing.T) {
	c, _, r, now := budgetFixture(t)
	r.ready = false
	record, _ := c.DriveAccepted(context.Background(), "budget")
	if record.Lifecycle.Provision.Step != StepObserveService {
		t.Fatal(record.Lifecycle)
	}
	for range 5 {
		*now = now.Add(2 * time.Second)
		record, _ = c.DriveAccepted(context.Background(), "budget")
	}
	if record.Status != StateProvisioning || record.Lifecycle.Provision.Step != StepObserveService {
		t.Fatal("pending reads charged as mutations")
	}
	*now = record.Lifecycle.Provision.StepStartedAt.Add(2 * time.Minute)
	record, _ = c.DriveAccepted(context.Background(), "budget")
	step := record.Lifecycle.Provision.Spec.ServiceSteps[0]
	if record.Status == StateFailed || step.Ready || step.Health != "degraded" || step.StartFailure == nil ||
		step.StartFailure.Stage != ServiceNotReady || step.StartFailure.ReasonCode != "service_health_timeout" {
		t.Fatalf("health bound: status=%s step=%+v failure=%+v", record.Status, step, step.StartFailure)
	}
	if serviceStartStep(record.Lifecycle.Provision.Step) {
		t.Fatalf("provisioning stayed on the service: %s", record.Lifecycle.Provision.Step)
	}
}
func TestProvisioningUnknownCleanupHoldsNamespace(t *testing.T) {
	c, repo, r, now := budgetFixture(t)
	r.uncertain = true
	record := repo.records["budget"]
	record.Status = StateDeleting
	record.Lifecycle.Provision.UncertainStep = StepEnsureServiceNetwork
	record.Lifecycle.Delete = &DeleteLifecycle{OperationID: "delete-budget", Force: true, Step: StepDeleteResources}
	slot := 1
	record.NamespaceSlot = &slot
	repo.records[record.ID] = record
	if err := c.deleteResources(record); err != nil {
		t.Fatal(err)
	}
	blocked := repo.records[record.ID]
	if blocked.Status == StateDeleted || !blocked.CleanupPending || blocked.NamespaceSlot == nil || blocked.Lifecycle.Provision.CleanupBlockedReason != "outcome_unknown" {
		t.Fatal("early 404 completed uncertain delete")
	}
	r.uncertain = false
	r.network = true
	*now = *blocked.Lifecycle.NextAttemptAt
	if err := c.deleteResources(blocked); err != nil {
		t.Fatal(err)
	}
	if repo.records[record.ID].Lifecycle.Provision.UncertainStep != "" {
		t.Fatal("late owned resource not resolved")
	}
}
func TestProvisioningProjectionHasActualServiceStages(t *testing.T) {
	_, repo, _, _ := budgetFixture(t)
	record := repo.records["budget"]
	for _, step := range []LifecycleStep{StepEnsureServiceNetwork, StepEnsureServiceImage, StepEnsureServiceVolume, StepEnsureServiceContainer, StepObserveService} {
		record.Lifecycle.Provision.Step = step
		p := publicRecord(record).Provisioning
		if p.Stage != "preparing_services" || p.Substage != string(step) || p.ServiceID != "mongo" || p.Deadline.IsZero() {
			t.Fatalf("projection=%+v", p)
		}
	}
}

type allocationRuntime struct {
	fakeRuntime
	denied bool
}

func (r *allocationRuntime) CheckAllocation() error {
	if r.denied {
		return appRuntime.ErrRuntimeCapabilityUnavailable
	}
	return nil
}
func (r *allocationRuntime) InvalidateCapabilities(string) { r.denied = true }
func TestAcceptedCreateSurvivesCapabilityInvalidation(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repo)
	runtime := &allocationRuntime{fakeRuntime: fakeRuntime{repository: repo}}
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("base-image"))
	if err != nil {
		t.Fatal(err)
	}
	request := CreateRequest{OwnerID: "owner", IdempotencyKey: "accepted-before-denial", ProfileID: environment.DefaultProfileID, ProfileRevision: 1}
	first, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	runtime.denied = true
	repeated, err := service.Create(context.Background(), request)
	if err != nil || repeated.ID != first.ID || runtime.creates != 1 {
		t.Fatal("accepted operation rejected or replaced", err)
	}
	request.IdempotencyKey = "new-after-denial"
	if _, err := service.Create(context.Background(), request); err != appRuntime.ErrRuntimeCapabilityUnavailable {
		t.Fatal("new allocation bypassed readiness", err)
	}
}

func TestProvisioningTransientRecoveryAndRetryAfter(t *testing.T) {
	c, repo, runtime, now := budgetFixture(t)
	runtime.networkErr = &appRuntime.ProvisioningFault{Reason: "dependency_unavailable", Cause: errdefs.ErrUnavailable, RetryAfter: 30 * time.Second}
	before := repo.records["budget"].Lifecycle.Provision.LastProgressAt
	record, err := c.DriveAccepted(context.Background(), "budget")
	if err != nil {
		t.Fatal(err)
	}
	if record.Lifecycle.NextAttemptAt.Sub(*now) != 30*time.Second || !record.Lifecycle.Provision.LastProgressAt.Equal(before) {
		t.Fatal("retry ignored hint or invented progress")
	}
	*now = *record.Lifecycle.NextAttemptAt
	runtime.networkErr = nil
	record, err = c.DriveAccepted(context.Background(), "budget")
	if err != nil {
		t.Fatal(err)
	}
	if !record.Lifecycle.Provision.ServiceNetworkConfirmed || runtime.networkCalls != 2 || !record.Lifecycle.Provision.Deadline.Equal(repo.records["budget"].Lifecycle.Provision.Deadline) {
		t.Fatal("transient recovery changed identity/budget")
	}
}
func TestProvisioningDeadlinePreventsNewDispatch(t *testing.T) {
	c, repo, runtime, now := budgetFixture(t)
	*now = repo.records["budget"].Lifecycle.Provision.Deadline
	record, err := c.DriveAccepted(context.Background(), "budget")
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StateFailed || runtime.networkCalls != 0 || record.Lifecycle.Retry.Reason != "provisioning_deadline_exceeded" {
		t.Fatalf("expired intent dispatched: %+v", record)
	}
}
func TestProvisioningTypedOutcomeWithoutSDKError(t *testing.T) {
	for _, outcome := range []appRuntime.ProvisioningOutcome{appRuntime.OutcomeIdentityConflict, appRuntime.OutcomePermanentFailure} {
		err := provisioningOutcomeError(appRuntime.ProvisioningResult{Outcome: outcome}, nil)
		if !appRuntime.PermanentProvisioningError(err) {
			t.Fatalf("outcome %s silently accepted", outcome)
		}
	}
}
