//go:build integration

package mongodb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const codexRestartOwner = "owner"

func TestInterruptedCodexLoginMongoRestart(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		closeLogin func(*testing.T, *codexLoginRestartFixture)
	}{
		{name: "before dispatch", closeLogin: closeCodexLoginBeforeDispatch},
		{name: "running PTY", closeLogin: closeCodexLoginWithPTY},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := startCodexLoginBeforeRestart(t)
			scenario.closeLogin(t, f)
			f.checkNextLogin(t)
		})
	}
}

type codexLoginRestartFixture struct {
	ctx                    context.Context
	store                  *Store
	uri                    string
	runtime                *codexRestartRuntime
	credentials            *credentials.Service
	login                  integrations.LoginFlow
	current                *integrations.Service
	unexpectedProvisioning <-chan struct{}
}

func startCodexLoginBeforeRestart(t *testing.T) *codexLoginRestartFixture {
	t.Helper()
	store, uri := providerMongoStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	rt := &codexRestartRuntime{removeAttempted: make(chan struct{})}
	old, creds, provisioning := codexRestartManager(t, store, rt, 1)
	login, err := old.StartCodexLogin(codexRestartOwner, 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-provisioning:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := old.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	return &codexLoginRestartFixture{ctx: ctx, store: store, uri: uri, runtime: rt, credentials: creds, login: login}
}

func (f *codexLoginRestartFixture) restart(t *testing.T) {
	t.Helper()
	f.current, _, f.unexpectedProvisioning = codexRestartManager(t, f.store, f.runtime, 2)
	f.current.StartCoordinator()
}

func (f *codexLoginRestartFixture) waitForClosure(t *testing.T) {
	t.Helper()
	wait := time.NewTicker(20 * time.Millisecond)
	defer wait.Stop()
	for {
		_, err := f.current.LoginFlow(codexRestartOwner, f.login.ID)
		if errors.Is(err, integrations.ErrLoginFlowNotFound) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-f.unexpectedProvisioning:
			t.Fatal("the replacement manager tried to provision the interrupted login")
		case <-f.ctx.Done():
			t.Fatal("the interrupted login did not reach its final state")
		case <-wait.C:
		}
	}
}

func closeCodexLoginBeforeDispatch(t *testing.T, f *codexLoginRestartFixture) {
	t.Helper()
	f.restart(t)
	f.waitForClosure(t)
}

func closeCodexLoginWithPTY(t *testing.T, f *codexLoginRestartFixture) {
	t.Helper()
	rt := f.runtime
	seedRunningCodexLogin(t, f.store, f.credentials, rt, f.login)
	f.restart(t)
	select {
	case <-rt.removeAttempted:
	case <-f.ctx.Done():
		t.Fatalf("cleanup never reached exact owner removal: terminal stop requested=%v", rt.terminated.Load())
	}
	flow, err := f.current.LoginFlow(codexRestartOwner, f.login.ID)
	if err != nil || flow.Status != "canceling" || !rt.terminated.Load() || rt.disposed.Load() {
		t.Fatalf("before removal: flow=%+v terminated=%v disposed=%v err=%v", flow, rt.terminated.Load(), rt.disposed.Load(), err)
	}
	if _, err := f.current.StartCodexLogin(codexRestartOwner, 1); err == nil {
		t.Fatal("a replacement login was accepted before owner removal")
	}
	rt.allowRemove.Store(true)
	f.waitForClosure(t)

	record, err := f.store.TerminalByID(f.ctx, "codex-login-"+f.login.ID)
	if err != nil || record.State != terminal.StateEnded || record.ClosedAt == nil ||
		record.EndReason != terminal.EndContainerStopped || rt.openRequested.Load() || !rt.disposed.Load() {
		t.Fatalf("after removal: terminal=%+v opened=%v disposed=%v err=%v", record, rt.openRequested.Load(), rt.disposed.Load(), err)
	}
}

func (f *codexLoginRestartFixture) checkNextLogin(t *testing.T) {
	t.Helper()
	if err := f.current.Shutdown(f.ctx); err != nil {
		t.Fatal(err)
	}
	reopened, err := Connect(f.ctx, f.uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	if err := reopened.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	next, _, _ := codexRestartManager(t, reopened, f.runtime, 3)
	replacement, err := next.StartCodexLogin(codexRestartOwner, 1)
	if err != nil || replacement.ID == f.login.ID {
		t.Fatalf("retry after cleanup: login=%+v err=%v", replacement, err)
	}
}
