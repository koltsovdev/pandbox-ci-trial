package integrations

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type undispatchedOwnerRuntime struct {
	*recoveringOwnerRuntime
	projections int
}

func (r *undispatchedOwnerRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	r.projections++
	return errors.New("projection cleanup must not run without a frozen image")
}

func TestNeverDispatchedPrivateHomeClosesWithoutFrozenImageAcrossRestart(t *testing.T) {
	for _, closeReason := range []string{"canceled", "preparation_failed"} {
		t.Run(closeReason, func(t *testing.T) {
			// Durable checkpoint after EnsureCodexOwnerHome and before frozen
			// spec persistence. Neither a create nor projection was dispatched.
			m := lifecycleRegressionMetadata(connectionClosing, stepCleanupInstaller)
			m.CloseReason, m.CloseOperationID = closeReason, "close-before-freeze"
			m.ContainerID, m.Image, m.ToolImage = "", "", ""
			m.ContainerDispatch = dispatchNotStarted
			home := appRuntime.CodexOwnerHome{EngineID: "engine", Volume: "fresh-home", Generation: m.Generation, InstallationID: "installation"}
			m.PrivateHome = &home
			r := &undispatchedOwnerRuntime{recoveringOwnerRuntime: &recoveringOwnerRuntime{fakeRuntime: &fakeRuntime{}, home: home, containers: map[string]appRuntime.Sandbox{}}}
			s := lifecycleRegressionService(t, r, fixedOwnerVersions(1))
			reserveLifecycleRegression(t, s, m)
			s.managerGeneration = 2 // resume the persisted close, not a new login
			for range 5 {
				err := s.reconcileCodexConnection(t.Context())
				if errors.Is(err, credentials.ErrNotFound) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.connections.load(t.Context(), "owner"); !errors.Is(err, credentials.ErrNotFound) {
				t.Fatalf("close retained: %v", err)
			}
			if !r.disposed || r.projections != 0 || r.deleted.Load() != 0 {
				t.Fatalf("disposal=%v projection=%d delete=%d", r.disposed, r.projections, r.deleted.Load())
			}
		})
	}
}

func TestUndispatchedCleanupDoesNotBypassAmbiguousOrPriorWriter(t *testing.T) {
	for _, condition := range []string{"dispatched", "recovery", "adopted", "revoke_unconfirmed"} {
		t.Run(condition, func(t *testing.T) {
			m := lifecycleRegressionMetadata(connectionClosing, stepClearProjection)
			m.ContainerID, m.Image = "", ""
			m.ContainerDispatch = dispatchNotStarted
			home := appRuntime.CodexOwnerHome{Volume: "home", Generation: m.Generation}
			m.PrivateHome = &home
			switch condition {
			case "dispatched":
				m.ContainerDispatch = dispatchStarted
			case "recovery":
				m.Recovery = &codexOwnerRecovery{}
			case "adopted":
				m.PrivateHome.AdoptedFrom.ContainerID = "prior-owner"
			case "revoke_unconfirmed":
				m.Retry.Reason = "projection_revoke_unconfirmed"
			}
			if !codexProjectionCleanupRequired(m) {
				t.Fatal("unsafe cleanup bypass")
			}
		})
	}
}

type retirementFailureRuntime struct {
	*recoveringOwnerRuntime
	failInspect bool
}

func (r *retirementFailureRuntime) Delete(ctx context.Context, expected appRuntime.Sandbox) error {
	if expected.ContainerID == "old-owner" && !r.failInspect {
		return errors.New("retained predecessor delete unavailable")
	}
	return r.recoveringOwnerRuntime.Delete(ctx, expected)
}
func (r *retirementFailureRuntime) Inspect(ctx context.Context, id string) (appRuntime.Sandbox, error) {
	if id == "old-owner" && r.failInspect {
		return appRuntime.Sandbox{}, errors.New("retained predecessor inspection unavailable")
	}
	return r.recoveringOwnerRuntime.Inspect(ctx, id)
}

func TestPredecessorRetirementFailureDoesNotStarveActiveHealth(t *testing.T) {
	for _, failure := range []string{"delete", "inspect"} {
		t.Run(failure, func(t *testing.T) {
			s, r, _ := newRecoveryFixture(t, "")
			var current storedCodexConnection
			for range 12 {
				if err := s.reconcileCodexConnection(t.Context()); err != nil {
					t.Fatal(err)
				}
				current, _ = s.connections.load(t.Context(), "owner")
				if current.Metadata.Phase == connectionActive && current.Metadata.Recovery != nil {
					break
				}
			}
			if current.Metadata.Phase != connectionActive || current.Metadata.Recovery == nil {
				t.Fatal("active retirement checkpoint not reached")
			}
			stale := time.Now().Add(-time.Hour)
			m := current.Metadata
			m.Health.Status.FreshUntil = &stale
			if err := s.commitCodexRecovery(t.Context(), "owner", current, m); err != nil {
				t.Fatal(err)
			}
			s.runtime = &retirementFailureRuntime{recoveringOwnerRuntime: r, failInspect: failure == "inspect"}
			s.managerGeneration = 2
			for range 2 {
				if err := s.reconcileCodexConnection(t.Context()); err == nil {
					t.Fatal("retirement failure hidden")
				}
				after, err := s.connections.load(t.Context(), "owner")
				if err != nil {
					t.Fatal(err)
				}
				if after.Metadata.Recovery == nil || after.Metadata.ContainerID != m.ContainerID || after.Metadata.Health.Status.State != "connected" || !after.Metadata.Health.Status.FreshUntil.After(time.Now()) {
					t.Fatalf("active health starved: %+v", after.Metadata)
				}
				status, err := s.Status(t.Context(), "owner")
				if err != nil || status.Codex.State != "connected" {
					t.Fatalf("published status=%+v err=%v", status, err)
				}
			}
		})
	}
}

type homeBeforeFreezeRuntime struct {
	*fakeRuntime
	entered     chan struct{}
	release     chan struct{}
	disposed    atomic.Bool
	projections atomic.Int32
}

func (r *homeBeforeFreezeRuntime) FreezeProvisioningSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	close(r.entered)
	<-r.release
	return spec, errors.New("injected frozen-spec preparation failure")
}
func (r *homeBeforeFreezeRuntime) DisposeCodexOwnerHome(context.Context, appRuntime.CodexOwnerHome) error {
	r.disposed.Store(true)
	return nil
}
func (r *homeBeforeFreezeRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	r.projections.Add(1)
	return errors.New("unexpected projection without create dispatch")
}
func TestCancelOrPreparationFailureAfterActualHomePersistenceRecoversOnRestart(t *testing.T) {
	for _, cancelLogin := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel=", cancelLogin), func(t *testing.T) {
			r := &homeBeforeFreezeRuntime{fakeRuntime: &fakeRuntime{}, entered: make(chan struct{}), release: make(chan struct{})}
			s := lifecycleRegressionService(t, r, fixedOwnerVersions(1))
			flow, err := s.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-r.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("frozen-spec boundary not reached")
			}
			checkpoint, err := s.connections.load(t.Context(), "owner")
			if err != nil || checkpoint.Metadata.PrivateHome == nil || checkpoint.Metadata.Image != "" || checkpoint.Metadata.ContainerDispatch != dispatchNotStarted {
				t.Fatalf("checkpoint=%+v err=%v", checkpoint.Metadata, err)
			}
			if cancelLogin {
				if err := s.CancelLogin("owner", flow.ID); err != nil {
					t.Fatal(err)
				}
			}
			close(r.release)
			waitForLoginFlowTerminal(t, t.Context(), s, flow.ID)
			if err := s.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			restarted, err := NewService(context.Background(), s.credentials, acceptingGitLab{}, fixedOwnerVersions(1), r, "base-image", "codex-image", s.logger)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restarted.Shutdown(context.Background()) })
			if err := restarted.SetManagerGeneration(2); err != nil {
				t.Fatal(err)
			}
			for range 8 {
				err := restarted.reconcileCodexConnection(t.Context())
				if errors.Is(err, credentials.ErrNotFound) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := restarted.connections.load(t.Context(), "owner"); !errors.Is(err, credentials.ErrNotFound) {
				t.Fatalf("restart retained canceled operation: %v", err)
			}
			if !r.disposed.Load() || r.projections.Load() != 0 || r.deleted.Load() != 0 {
				t.Fatal("incorrect undispatched owner cleanup")
			}
		})
	}
}
