package docker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// sharedRecoveryRuntime is a shared Runtime over the boundary fake whose
// runtime agent announces a new incarnation, as after a container restart.
func sharedRecoveryRuntime(t *testing.T, announce func(*appRuntime.AgentIdentity)) (*Runtime, *sharedTestEngine, appRuntime.Sandbox) {
	t.Helper()
	base, expected := ownedRetentionEngine()
	base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
	engine := &sharedTestEngine{retentionEngine: base, identity: announce}
	r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	t.Cleanup(r.closeSharedChannels)
	return r, engine, expected
}

func newIncarnation(identity *appRuntime.AgentIdentity) { identity.Incarnation = "incarnation-2" }

func openWithin(r *Runtime, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return r.OpenAgent(ctx, expected)
}

// A caller still pinned to the previous incarnation (output reconciliation
// with an old grant) meets the new runtime first. Its rejection is its
// own: the unpinned recovery that follows within the retry delay gets the
// channel of the new incarnation, and the old pin stays rejected. The same
// holds in the reverse order, and over one physical transport.
func TestSharedChannelOldPinDoesNotDecideForRecovery(t *testing.T) {
	for _, pinnedFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "old-pin-first", false: "recovery-first"}[pinnedFirst], func(t *testing.T) {
			r, engine, expected := sharedRecoveryRuntime(t, newIncarnation)
			old := expected
			old.RuntimeIncarnation = "incarnation"
			pinned := func() {
				t.Helper()
				if _, err := openWithin(r, old); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
					t.Fatalf("old pin: %v", err)
				}
			}
			if pinnedFirst {
				pinned()
			}
			bridge, err := openWithin(r, expected)
			if err != nil {
				t.Fatalf("recovery: %v", err)
			}
			if got := bridge.Identity().Incarnation; got != "incarnation-2" {
				t.Fatalf("recovery got incarnation %q", got)
			}
			_ = bridge.Close()
			pinned()
			current := expected
			current.RuntimeIncarnation = "incarnation-2"
			if b, err := openWithin(r, current); err != nil {
				t.Fatalf("pin of the new incarnation: %v", err)
			} else {
				_ = b.Close()
			}
			if n := engine.opens.Load(); n != 1 {
				t.Fatalf("%d physical opens", n)
			}
		})
	}
}

// Old pinned callers and the recovery race on a fresh sandbox transport:
// every old pin is rejected and every recovery gets the new incarnation.
func TestSharedChannelOldPinsRacingRecovery(t *testing.T) {
	for range 20 {
		r, _, expected := sharedRecoveryRuntime(t, newIncarnation)
		old := expected
		old.RuntimeIncarnation = "incarnation"
		var group sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 8 {
			group.Go(func() {
				if i%2 == 0 {
					if _, err := openWithin(r, old); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
						errs <- errors.Join(errors.New("old pin admitted"), err)
					}
					return
				}
				bridge, err := openWithin(r, expected)
				if err != nil {
					errs <- err
					return
				}
				if bridge.Identity().Incarnation != "incarnation-2" {
					errs <- errors.New("recovery got the old incarnation")
				}
				_ = bridge.Close()
			})
		}
		group.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}
}

// A runtime agent of another owner is still refused to everyone: the
// unpinned recovery included, and the refusal is not lifted for it.
func TestSharedChannelStillRefusesAnotherOwner(t *testing.T) {
	for name, announce := range map[string]func(*appRuntime.AgentIdentity){
		"session":      func(i *appRuntime.AgentIdentity) { i.SessionID = "neighbor" },
		"installation": func(i *appRuntime.AgentIdentity) { i.InstallationID = "other-installation" },
		"role":         func(i *appRuntime.AgentIdentity) { i.Role = appRuntime.RoleLogin },
	} {
		t.Run(name, func(t *testing.T) {
			r, _, expected := sharedRecoveryRuntime(t, announce)
			for range 2 {
				if _, err := openWithin(r, expected); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
					t.Fatalf("another owner admitted: %v", err)
				}
			}
			foreign := expected
			foreign.SessionID = "neighbor"
			if _, err := openWithin(r, foreign); err == nil {
				t.Fatal("a caller of another sandbox was admitted")
			}
		})
	}
}

// The container was stopped: opens failed and the failure is cached with
// its retry delay. A retained start drops it, so the recovery's unpinned
// open right after the start reaches the started runtime at once.
func TestSharedChannelFailureBeforeAStartDoesNotAnswerAfterIt(t *testing.T) {
	r, engine, expected := sharedRecoveryRuntime(t, nil)
	engine.fail.Store(true)
	for range 3 {
		if _, err := openWithin(r, expected); err == nil {
			t.Fatal("open of a stopped runtime succeeded")
		}
		r.sharedMu.Lock()
		if e := r.shared[expected.ContainerID]; e != nil {
			e.retryAt = time.Now().Add(-time.Second)
		}
		r.sharedMu.Unlock()
	}
	if _, err := openWithin(r, expected); err == nil {
		t.Fatal("open of a stopped runtime succeeded")
	}
	engine.fail.Store(false)
	if _, err := openWithin(r, expected); err == nil {
		t.Fatal("the cached failure was expected to answer before the start")
	}
	r.forgetSharedFailure(expected.ContainerID)
	bridge, err := openWithin(r, expected)
	if err != nil {
		t.Fatalf("open after the start: %v", err)
	}
	_ = bridge.Close()
	// An established transport is not dropped.
	r.forgetSharedFailure(expected.ContainerID)
	opens := engine.opens.Load()
	if b, err := openWithin(r, expected); err != nil || engine.opens.Load() != opens {
		t.Fatalf("established transport reopened: %v opens %d->%d", err, opens, engine.opens.Load())
	} else {
		_ = b.Close()
	}
}

// A retained start of the workspace drops a failure cached for it.
func TestRetainedStartForgetsACachedChannelFailure(t *testing.T) {
	e := newRetainedEngine()
	r := &Runtime{engine: e, installationID: "installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	t.Cleanup(r.closeSharedChannels)
	for _, running := range []bool{false, true} {
		failed := &sharedChannel{ready: make(chan struct{}), err: appRuntime.ErrSandboxContainerStopped, retryAt: time.Now().Add(time.Minute)}
		close(failed.ready)
		r.sharedMu.Lock()
		r.shared["workspace"] = failed
		r.sharedMu.Unlock()
		before, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
		if err != nil || before.Sandbox.Running != running {
			t.Fatalf("before: %+v %v", before, err)
		}
		if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes); err != nil {
			t.Fatal(err)
		}
		r.sharedMu.Lock()
		_, cached := r.shared["workspace"]
		r.sharedMu.Unlock()
		if cached {
			t.Fatalf("running=%v: the failure from before the start is still cached", running)
		}
	}
}
