//go:build integration

package mongodb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type noDispatchRecoveryRuntime struct {
	appRuntime.ProvisioningRuntime
	appRuntime.SandboxRuntime
	appRuntime.ServiceResourceRuntime
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (r *noDispatchRecoveryRuntime) EnsureServiceNetwork(context.Context, string, string, string) (appRuntime.ProvisioningResult, error) {
	r.calls.Add(1)
	close(r.entered)
	<-r.release
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}

func (r *noDispatchRecoveryRuntime) EnsureImage(context.Context, string, string) (string, error) {
	return "", errors.New("stop after service network recovery")
}

type noDispatchRecoveryProvisioner struct{}

func (noDispatchRecoveryProvisioner) Prepare(context.Context, session.Record) error { return nil }

type noDispatchRecoveryImages struct{}

func (noDispatchRecoveryImages) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "sha256:fixture", []session.Tool{}, nil
}

type lostMongoAcknowledgementRepository struct {
	*Store
	markerAckLoss    bool
	readbackFailures int
}

func (r *lostMongoAcknowledgementRepository) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operationID string, patch session.LifecyclePatch, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	updated, outcome, err := r.Store.CommitSessionLifecycle(ctx, id, revision, generation, operationID, patch, now)
	if err == nil && outcome == session.LifecycleApplied && r.markerAckLoss && patch.Lifecycle.Provision.DispatchAttempts == 1 && patch.Lifecycle.Provision.UncertainStep == patch.Lifecycle.Provision.Step && patch.Lifecycle.Provision.NoDispatchProof == nil {
		r.markerAckLoss = false
		r.readbackFailures = 1
		return session.Record{}, "", errors.New("injected lost Mongo lifecycle acknowledgement")
	}
	return updated, outcome, err
}

func (r *lostMongoAcknowledgementRepository) SessionByID(ctx context.Context, id string) (session.Record, error) {
	if r.readbackFailures > 0 {
		r.readbackFailures--
		return session.Record{}, errors.New("injected failed immediate Mongo readback")
	}
	return r.Store.SessionByID(ctx, id)
}

func insertNoDispatchRecoveryIntent(t *testing.T, s *Store, ctx context.Context) session.Record {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	intent := session.Record{
		ID: "provision-no-dispatch-recovery", OwnerID: "owner", Capabilities: []string{},
		IdempotencyKey: "no-dispatch-recovery-key", RequestFingerprint: strings.Repeat("a", 64),
		Status: session.StateProvisioning, SandboxImage: "sha256:fixture", Lifecycle: session.NewLifecycle("provision-no-dispatch-recovery", now),
		CreatedAt: now, UpdatedAt: now,
		Environment: &environment.Resolution{WorkspaceImage: "sha256:fixture", Services: []environment.Service{{ID: "mongo", Image: "mongo@sha256:fixture", PlatformDigest: "sha256:fixture"}}},
	}
	intent.Lifecycle.Provision.Step = session.StepEnsureServiceNetwork
	intent.Lifecycle.Provision.Spec = session.FrozenProvisionSpec{
		Version: 1, BaseImage: "sha256:fixture", Fingerprint: strings.Repeat("b", 64),
		Environment: intent.Environment, Tools: []session.Tool{}, ServiceSteps: []session.FrozenServiceStep{{ID: "mongo"}},
	}
	record, outcome, err := s.InsertSessionIntentRecord(ctx, intent, 0)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert %s %v", outcome, err)
	}
	_, outcome, err = s.ClaimSessionLifecycle(ctx, record.ID, record.Lifecycle.Revision, 1, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("claim %s %v", outcome, err)
	}

	return record
}

func TestProvisioningMarkerLostAckAndFailedReadbackRecoversNoDispatch(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	record := insertNoDispatchRecoveryIntent(t, s, ctx)

	runtime := &noDispatchRecoveryRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	repository := &lostMongoAcknowledgementRepository{Store: s, markerAckLoss: true}
	controller, err := session.NewController(ctx, 1, repository, runtime, runtime, noDispatchRecoveryProvisioner{}, noDispatchRecoveryImages{}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	first, firstErr := controller.DriveAccepted(ctx, record.ID)
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	if repository.markerAckLoss || repository.readbackFailures != 0 || first.Lifecycle.Provision.UncertainStep != session.StepEnsureServiceNetwork {
		t.Fatalf("committed marker acknowledgement/readback fault was not exercised: marker_injected=%v readback_failures=%d lifecycle=%+v", !repository.markerAckLoss, repository.readbackFailures, first.Lifecycle.Provision)
	}
	if runtime.calls.Load() != 0 {
		t.Fatalf("provider called before dispatch proof: %d", runtime.calls.Load())
	}
	current, err := s.SessionByID(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Lifecycle.Provision.UncertainStep != session.StepEnsureServiceNetwork || current.Lifecycle.Provision.NoDispatchProof != nil {
		t.Fatalf("lost marker evidence was not retained: %+v", current.Lifecycle.Provision)
	}

	// The same live executor still owns exact proof that it never invoked the
	// provider. It persists that proof before any later pass can dispatch.
	driven := make(chan error, 1)
	go func() {
		_, driveErr := controller.DriveAccepted(ctx, record.ID)
		driven <- driveErr
	}()
	select {
	case <-runtime.entered:
	case <-ctx.Done():
		t.Fatal("provider did not resume after the durable no-dispatch proof")
	}
	current, err = s.SessionByID(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	proof := current.Lifecycle.Provision.NoDispatchProof
	if proof == nil || proof.OwnerGeneration != 1 || proof.Attempt != 1 || proof.Step != session.StepEnsureServiceNetwork || runtime.calls.Load() != 1 {
		t.Fatalf("recovered proof=%+v uncertain=%q provider calls=%d", proof, current.Lifecycle.Provision.UncertainStep, runtime.calls.Load())
	}
	close(runtime.release)
	if driveErr := <-driven; driveErr != nil {
		t.Fatal(driveErr)
	}
	if runtime.calls.Load() != 1 {
		t.Fatalf("confirmed no-dispatch did not safely resume once: calls=%d", runtime.calls.Load())
	}
	t.Log("provisioning-no-dispatch-mongo: PASS; Mongo committed marker with injected lost repository acknowledgement/readback; live proof persisted before one safe provider call")
}

func TestProvisioningBudgetDurableCASAndLostAcknowledgement(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	intent := session.Record{ID: "provision-budget", OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: "budget-key", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning, SandboxImage: "sha256:fixture", Lifecycle: session.NewLifecycle("provision-budget", now), CreatedAt: now, UpdatedAt: now}
	if _, out, err := s.InsertSessionIntentRecord(ctx, intent, 0); err != nil || out != session.LifecycleApplied {
		t.Fatalf("insert %s %v", out, err)
	}
	lost := func() {
		t.Helper()
		err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{"failCommands": bson.A{"findAndModify"}, "writeConcernError": bson.M{"code": 64, "errmsg": "lost lifecycle acknowledgement"}}}}).Err()
		if err != nil {
			t.Fatal(err)
		}
	}
	lost()
	record, out, err := s.ClaimSessionLifecycle(ctx, intent.ID, 1, 1, now)
	if err != nil || out != session.LifecycleApplied {
		t.Fatalf("lost claim %s %v", out, err)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Step = session.StepEnsureServiceNetwork
	lifecycle.Provision.DispatchAttempts = 1
	lifecycle.Provision.ResourcesMayExist = true
	lifecycle.Provision.UncertainStep = session.StepEnsureServiceNetwork
	lifecycle.Provision.Spec = session.FrozenProvisionSpec{Version: 1, BaseImage: "sha256:fixture", Fingerprint: strings.Repeat("b", 64), Tools: []session.Tool{}}
	lost()
	record, out, err = s.CommitSessionLifecycle(ctx, record.ID, record.Lifecycle.Revision, 1, lifecycle.Provision.OperationID, session.LifecyclePatch{Lifecycle: lifecycle}, now)
	if err != nil || out != session.LifecycleApplied {
		t.Fatalf("lost dispatch marker %s %v", out, err)
	}
	var wg sync.WaitGroup
	outcomes := make(chan session.LifecycleWriteOutcome, 12)
	for range 12 {
		wg.Go(func() {
			_, out, err := s.ClaimSessionLifecycle(ctx, record.ID, record.Lifecycle.Revision, 2, now)
			if err != nil {
				t.Error(err)
			}
			outcomes <- out
		})
	}
	wg.Wait()
	close(outcomes)
	applied := 0
	for out := range outcomes {
		if out == session.LifecycleApplied {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("concurrent owners=%d", applied)
	}
	current, err := s.SessionByID(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Lifecycle.Provision.Deadline.Equal(intent.Lifecycle.Provision.Deadline) || current.Lifecycle.Provision.DispatchAttempts != 1 || current.Lifecycle.Provision.UncertainStep != session.StepEnsureServiceNetwork {
		t.Fatal("restart reset dispatch/budget")
	}
	lifecycle = current.Lifecycle.Clone()
	lifecycle.Provision.FailedStep = lifecycle.Provision.Step
	lifecycle.Provision.Step = session.StepFailed
	lifecycle.Retry = session.RetryState{Reason: "permission_denied", Attempts: 1}
	next := now.Add(time.Minute)
	lifecycle.NextAttemptAt = &next
	failed, cleanup, reason := session.StateFailed, true, "Docker provisioning failed: permission_denied"
	current, out, err = s.CommitSessionLifecycle(ctx, current.ID, current.Lifecycle.Revision, 2, lifecycle.Provision.OperationID, session.LifecyclePatch{Status: &failed, CleanupPending: &cleanup, Failure: &reason, Lifecycle: lifecycle}, now)
	if err != nil || out != session.LifecycleApplied {
		t.Fatal(out, err)
	}
	due, err := s.ListDueSessionIDs(ctx, next, session.LifecycleCursor{}, 8)
	if err != nil || len(due) != 1 || due[0].ID != intent.ID || current.ContainerID != "" {
		t.Fatalf("empty workspace cleanup scan %v %v", due, err)
	}
	if _, out, err := s.CommitSessionLifecycle(ctx, record.ID, record.Lifecycle.Revision, 1, record.Lifecycle.Provision.OperationID, session.LifecyclePatch{Lifecycle: record.Lifecycle}, now); err != nil || out != session.LifecycleConflict {
		t.Fatal("late old generation overwrote terminal outcome")
	}
	t.Log("provisioning-durable-budget: PASS; committed lost acknowledgements joined; 12 concurrent claims have one owner; restart budget and empty-workspace cleanup retained")
}
