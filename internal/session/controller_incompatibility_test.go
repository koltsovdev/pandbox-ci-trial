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

type retentionRuntime struct {
	fakeRuntime
	stops        int
	stopErr      error
	stopHook     func()
	serviceStops []string
}

func (r *retentionRuntime) Stop(_ context.Context, expected appRuntime.Sandbox) (appRuntime.Sandbox, error) {
	r.stops++
	if r.stopErr != nil {
		return appRuntime.Sandbox{}, r.stopErr
	}
	actual := *r.inspectSandbox
	actual.Running = false
	r.inspectSandbox = &actual
	if r.stopHook != nil {
		r.stopHook()
	}
	return actual, nil
}
func retentionFixture(t *testing.T, state State) (*Controller, *sessionRepo, *retentionRuntime) {
	t.Helper()
	now := time.Now().UTC()
	l := NewLifecycle("retained", now)
	l.Provision.Step = StepObserveReady
	l.Provision.Spec.BaseImage = "image"
	l.Provision.Spec.Fingerprint = "frozen"
	l.NextAttemptAt = nil
	rec := Record{ID: "retained", OwnerID: "owner", ContainerID: "container", Status: state, Lifecycle: l, RuntimeReachable: true, CleanupPending: true}
	repo := &sessionRepo{records: map[string]Record{rec.ID: rec}, byKey: map[string]string{}}
	actual := rec.RuntimeIdentity()
	actual.RuntimeProtocol = appRuntime.AgentProtocolV1
	actual.RuntimeContract = "8"
	actual.Running = true
	rt := &retentionRuntime{fakeRuntime: fakeRuntime{inspectSandbox: &actual}}
	c, e := NewController(context.Background(), 1, repo, rt, rt, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, repo, rt
}
func TestControllerRetainsUnsupportedWorkspaceBeforeFailedCleanup(t *testing.T) {
	for _, state := range []State{StateReady, StateFailed} {
		t.Run(string(state), func(t *testing.T) {
			c, repo, rt := retentionFixture(t, state)
			for range 8 {
				if e := c.advance("retained"); e != nil {
					t.Fatal(e)
				}
			}
			rec, _ := repo.SessionByID(t.Context(), "retained")
			if rec.Status != State("incompatible") || rt.deletes != 0 || rt.stops == 0 || rt.inspectSandbox.Running {
				t.Fatalf("retention failed: status=%s stops=%d deletes=%d running=%v", rec.Status, rt.stops, rt.deletes, rt.inspectSandbox.Running)
			}
		})
	}
}

func TestRetentionRestartContinuesProofAndChildRecovery(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateFailed)
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	} // durable intent, before Stop
	rec, _ := repo.SessionByID(t.Context(), "retained")
	detected := rec.Lifecycle.Incompatibility.DetectedAt
	if rec.Status != StateIncompatible || rec.RetainedWorkspaceStopped() {
		t.Fatalf("intent=%+v", rec)
	}
	// Stop succeeds but its completion is lost. Replaying the same durable step
	// must inspect/stop idempotently and retain the original detected timestamp.
	actual := *rt.inspectSandbox
	actual.Running = false
	rt.inspectSandbox = &actual
	c.generation = 2
	for range 7 {
		if err := c.advance("retained"); err != nil {
			t.Fatal(err)
		}
	}
	rec, _ = repo.SessionByID(t.Context(), "retained")
	if rec.Lifecycle.Incompatibility.StoppedAt == nil || !rec.Lifecycle.Incompatibility.DetectedAt.Equal(detected) || rt.deletes != 0 || rec.Lifecycle.NextAttemptAt != nil {
		t.Fatalf("recovery=%+v deletes=%d", rec, rt.deletes)
	}
	stops := rt.stops
	for range 3 {
		if err := c.advance("retained"); err != nil {
			t.Fatal(err)
		}
	}
	if rt.stops != stops {
		t.Fatal("completed retention continuously probes")
	}
	c.generation = 3
	for range 6 {
		if err := c.advance("retained"); err != nil {
			t.Fatal(err)
		}
	}
	rec, _ = repo.SessionByID(t.Context(), "retained")
	if rec.Lifecycle.ResourcesRecoveredGeneration != 3 || rt.deletes != 0 {
		t.Fatalf("second restart=%+v", rec)
	}
}

func TestRetentionBlockedDoesNotClaimStoppedOrResetRetry(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateReady)
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	rt.stopErr = context.DeadlineExceeded
	for i := 1; i <= 3; i++ {
		rec, _ := repo.SessionByID(t.Context(), "retained")
		c.now = func() time.Time { return rec.Lifecycle.NextAttemptAt.Add(time.Second) }
		if err := c.advance("retained"); err == nil {
			t.Fatal("missing stop failure")
		}
	}
	rec, _ := repo.SessionByID(t.Context(), "retained")
	if rec.PublicIncompatibility().Stage != "blocked" || rec.RetainedWorkspaceStopped() || rec.Lifecycle.Retry.Attempts != 3 || rt.deletes != 0 {
		t.Fatalf("blocked=%+v", rec.PublicIncompatibility())
	}
	c.generation = 2
	c.now = func() time.Time { return rec.Lifecycle.NextAttemptAt.Add(time.Second) }
	_ = c.advance("retained")
	rec, _ = repo.SessionByID(t.Context(), "retained")
	if rec.Lifecycle.Retry.Attempts != 4 {
		t.Fatal("restart reset retry")
	}
}

func TestRetentionObservationCannotOverwriteAcceptedForceDelete(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateReady)
	c.repository = &forceBeforeRuntimeLossRepo{sessionRepo: repo, now: time.Now()}
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	rec, _ := repo.SessionByID(t.Context(), "retained")
	if rec.Lifecycle.PendingDelete == nil || rec.Status == StateIncompatible || rt.stops != 0 {
		t.Fatalf("stale retention overrode delete: %+v", rec)
	}
}

func TestRetentionTransientAndOwnershipFailuresCannotStop(t *testing.T) {
	for _, kind := range []string{"timeout", "ownership", "current-contract"} {
		t.Run(kind, func(t *testing.T) {
			c, repo, rt := retentionFixture(t, StateReady)
			switch kind {
			case "timeout":
				rt.inspectErr = context.DeadlineExceeded
			case "ownership":
				rt.inspectSandbox.OperationID = "neighbor"
			case "current-contract":
				rt.inspectSandbox.RuntimeContract = appRuntime.CurrentContractDigest()
			}
			_ = c.advance("retained")
			rec, _ := repo.SessionByID(t.Context(), "retained")
			if rec.Status == StateIncompatible || rt.stops != 0 || rt.deletes != 0 {
				t.Fatalf("unsafe classification=%+v", rec)
			}
		})
	}
}

func (r *retentionRuntime) StopServiceContainer(_ context.Context, spec appRuntime.ServiceResourceSpec) error {
	if r.inspectSandbox.Running {
		return appRuntime.ErrTerminationUnconfirmed
	}
	r.serviceStops = append(r.serviceStops, spec.ContainerID)
	return nil
}
func TestRetentionStopsWorkspaceBeforeFrozenServiceAndRecoversChildren(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateFailed)
	rec := repo.records["retained"]
	rec.Lifecycle.Provision.Spec.Environment = &environment.Resolution{Services: []environment.Service{{ID: "mongo", Image: "frozen-image"}}}
	rec.Lifecycle.Provision.Spec.ServiceSteps = []FrozenServiceStep{{ID: "mongo", ContainerID: "frozen-service"}}
	repo.records[rec.ID] = rec
	for range 8 {
		if err := c.advance("retained"); err != nil {
			t.Fatal(err)
		}
	}
	rec = repo.records["retained"]
	if len(rt.serviceStops) != 1 || rt.serviceStops[0] != "frozen-service" || rec.PublicIncompatibility().Stage != "stopped" || rt.deletes != 0 {
		t.Fatalf("retention service=%+v calls=%v", rec.PublicIncompatibility(), rt.serviceStops)
	}
}
func TestLateStopCompletionCannotUndoForceDelete(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateReady)
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	rt.stopHook = func() {
		_, _ = repo.RequestSessionDeletion(t.Context(), "retained", "confirmed-delete", DeleteOptions{Force: true}, time.Now())
	}
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	rec := repo.records["retained"]
	if rec.Lifecycle.PendingDelete == nil || rec.Lifecycle.PendingDelete.OperationID != "confirmed-delete" || rec.Lifecycle.Incompatibility.WorkspaceStoppedAt != nil {
		t.Fatalf("stale stop lost delete=%+v", rec)
	}
	service, err := NewService(repo, rt, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	_ = service.SetController(c)
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	if rec = repo.records["retained"]; rec.Status != StateDeleting || rec.Lifecycle.Delete.OperationID != "confirmed-delete" {
		t.Fatalf("delete did not win=%+v", rec)
	}
}

func TestOwnedWorkspaceMissingContractIsRetainedWithoutDeletion(t *testing.T) {
	c, repo, rt := retentionFixture(t, StateReady)
	rt.inspectSandbox.RuntimeContract = ""
	if err := c.advance("retained"); err != nil {
		t.Fatal(err)
	}
	rec, _ := repo.SessionByID(t.Context(), "retained")
	if rec.Status != StateIncompatible || rec.Lifecycle.Incompatibility == nil || rec.Lifecycle.Incompatibility.Runtime.ReasonCode != "runtime_contract_missing" || rt.deletes != 0 {
		t.Fatalf("missing contract observation=%+v", rec)
	}
}
