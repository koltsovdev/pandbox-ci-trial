package integrations

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

func TestWorkspaceChangeWakesOwnerLaunchWaiters(t *testing.T) {
	service := &Service{}
	first, stopFirst := service.watchWorkspaceChanges("owner")
	second, stopSecond := service.watchWorkspaceChanges("owner")
	other, stopOther := service.watchWorkspaceChanges("other")
	defer stopOther()
	service.notifyWorkspace("owner")
	service.notifyWorkspace("owner") // Coalesces without blocking the publisher.
	for _, changed := range []<-chan struct{}{first, second} {
		select {
		case <-changed:
		default:
			t.Fatal("publication was lost before the waiter selected")
		}
	}
	select {
	case <-other:
		t.Fatal("another owner's publication woke the waiter")
	default:
	}
	stopFirst()
	stopSecond()
	if len(service.workspaceWatchers["owner"]) != 0 {
		t.Fatal("launch waiters retained after unsubscribe")
	}
}

func TestLaunchObservationWaitHonorsCancellation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("regression-generation", time.Now().Add(time.Minute), time.Now().Add(time.Hour))}
	runtime.onReceive = func() { once.Do(func() { close(entered); <-release }) }
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.Acceptance, metadata.Health = codexAcceptanceAccepted, nil
	reserveLifecycleRegression(t, service, metadata)
	service.StartCoordinator()
	defer close(release)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("coordinator did not observe owner")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := service.launchStatus(ctx, "owner"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch wait did not honor caller deadline: %v", err)
	}
	service.notifyMu.RLock()
	defer service.notifyMu.RUnlock()
	if len(service.workspaceWatchers["owner"]) != 0 {
		t.Fatal("canceled launch retained its subscription")
	}
}

func TestLaunchWaitsForFirstCodexObservationAfterManagerRestart(t *testing.T) {
	for _, finalState := range []string{"connected", "reconnect_required"} {
		t.Run(finalState, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("regression-generation", time.Now().Add(time.Minute), time.Now().Add(time.Hour))}
			runtime.status["status"].(map[string]any)["state"] = finalState
			runtime.onReceive = func() { once.Do(func() { close(entered); <-release }) }
			service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
			metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
			metadata.Acceptance = codexAcceptanceAccepted
			metadata.Health = nil
			reserveLifecycleRegression(t, service, metadata)
			status, err := service.Status(t.Context(), "owner")
			if err != nil || status.Codex.Reason != "owner_check_pending" || status.Codex.CanLaunch {
				t.Fatalf("startup status=%+v err=%v", status, err)
			}
			service.StartCoordinator()
			select {
			case <-entered:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("coordinator did not observe owner")
			}
			done := make(chan error, 1)
			go func() { done <- service.CheckLaunch(t.Context(), "owner", agents.Codex) }()
			select {
			case err := <-done:
				close(release)
				t.Fatalf("false early launch decision: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			select {
			case err := <-done:
				if (err == nil) != (finalState == "connected") {
					t.Fatalf("launch after observation=%v, state=%s", err, finalState)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("launch did not follow coordinator result")
			}
		})
	}
}
