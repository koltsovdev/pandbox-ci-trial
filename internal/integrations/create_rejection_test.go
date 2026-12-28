package integrations

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type rejectedOwnerCreateRuntime struct {
	*fakeRuntime
	entered        chan struct{}
	release        chan struct{}
	outcome        appRuntime.ProvisioningOutcome
	withError      bool
	once           sync.Once
	ambiguousFirst bool
	calls          int
}

func (r *rejectedOwnerCreateRuntime) EnsureSandbox(context.Context, appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	r.calls++
	if r.ambiguousFirst && r.calls == 1 {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, errors.New("lost Create acknowledgement")
	}
	r.once.Do(func() { close(r.entered) })
	<-r.release
	result := appRuntime.ProvisioningResult{Outcome: r.outcome, Reason: "permission_denied"}
	if r.outcome == appRuntime.OutcomeNotDispatched {
		result.Reason = "local_image_missing"
	}
	if r.withError {
		return result, &appRuntime.ProvisioningFault{Outcome: r.outcome, Reason: result.Reason, Cause: errors.New("create rejected")}
	}
	return result, nil
}

func TestCancelRejectedCodexOwnerCreateReleasesReservation(t *testing.T) {
	for _, outcome := range []appRuntime.ProvisioningOutcome{appRuntime.OutcomeRejected, appRuntime.OutcomePermanentFailure, appRuntime.OutcomeNotDispatched} {
		for _, withError := range []bool{false, true} {
			t.Run(string(outcome)+map[bool]string{false: "/result", true: "/error"}[withError], func(t *testing.T) {
				assertRejectedOwnerCleanup(t, outcome, withError)
			})
		}
	}
}

func assertRejectedOwnerCleanup(t *testing.T, outcome appRuntime.ProvisioningOutcome, withError bool) {
	t.Helper()
	runtime := &rejectedOwnerCreateRuntime{fakeRuntime: &fakeRuntime{}, entered: make(chan struct{}), release: make(chan struct{}), outcome: outcome, withError: withError}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	service.StartCoordinator()
	cancelRejectedCreate(t, service, runtime)
	waitForReleasedReservation(t, service)
	next, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatalf("reconnect remains blocked: %v", err)
	}
	_ = service.CancelLogin("owner", next.ID)
}

func TestCanceledRetryCannotDischargeEarlierAmbiguousCreate(t *testing.T) {
	for _, outcome := range []appRuntime.ProvisioningOutcome{appRuntime.OutcomeNotDispatched, appRuntime.OutcomeRejected, appRuntime.OutcomePermanentFailure} {
		for _, withError := range []bool{false, true} {
			t.Run(string(outcome)+map[bool]string{false: "/result", true: "/error"}[withError], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					assertAmbiguousCreateRetained(t, outcome, withError)
				})
			})
		}
	}
}

func assertAmbiguousCreateRetained(t *testing.T, outcome appRuntime.ProvisioningOutcome, withError bool) {
	t.Helper()
	runtime := &rejectedOwnerCreateRuntime{fakeRuntime: &fakeRuntime{}, entered: make(chan struct{}), release: make(chan struct{}), outcome: outcome, withError: withError, ambiguousFirst: true}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	cancelRejectedCreate(t, service, runtime)
	waitForRejectedFlowExit(t, service)
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	metadata := normalizeCodexConnection(stored.Metadata)
	if metadata.Phase != connectionClosing || metadata.ContainerDispatch != dispatchStarted || metadata.CloseReason == "confirmed_missing_owner" {
		t.Fatalf("later retry erased an ambiguous Create obligation: %+v", metadata)
	}
	if _, err := service.StartCodexLogin("owner", 1); err == nil {
		t.Fatal("reconnect reused an unresolved owner reservation")
	}
}

func waitForRejectedFlowExit(t *testing.T, service *Service) {
	t.Helper()
	done := make(chan struct{})
	go func() { service.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled owner executor did not exit")
	}
}

func cancelRejectedCreate(t *testing.T, service *Service, runtime *rejectedOwnerCreateRuntime) {
	t.Helper()
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitForRejectedCreate(t, runtime.entered)
	if err := service.CancelLogin("owner", flow.ID); err != nil {
		t.Fatal(err)
	}
	close(runtime.release)
}

func waitForRejectedCreate(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("owner Create never started")
	}
}

func waitForReleasedReservation(t *testing.T, service *Service) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err := service.connections.load(context.Background(), "owner")
		if errors.Is(err, credentials.ErrNotFound) {
			// Durable cleanup and the local executor's terminal projection are
			// separate transitions. Reconnect requires both to be confirmed.
			service.mu.Lock()
			active := false
			for _, flow := range service.flows {
				active = active || flow.ownerID == "owner" && (flow.flow.Status == "starting" || flow.flow.Status == "waiting" || flow.flow.Status == "canceling" || flow.flow.Status == "cleanup_pending")
			}
			service.mu.Unlock()
			if !active {
				return
			}
		} else if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rejected Create retained the canceled login reservation")
}
