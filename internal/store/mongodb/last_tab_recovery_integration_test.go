//go:build integration

package mongodb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type closeRecoveryRuntime struct {
	lastTabSandboxRuntime
	deletes    atomic.Int32
	agentCalls atomic.Int32
}

func (r *closeRecoveryRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	r.deletes.Add(1)
	return nil
}
func (r *closeRecoveryRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.agentCalls.Add(1)
	return nil, errors.New("unresponsive guest must not be contacted by force deletion")
}

func closeRecoveryFixture(t *testing.T) (*Store, *terminal.Service, *auth.Service, *closeRecoveryRuntime, session.Record) {
	t.Helper()
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		t.Skip("MONGO_TEST_URI is required")
	}
	uri, name := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, name) })
	store, err := Open(t.Context(), uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close(context.Background()) })
	preferences, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = preferences.Bootstrap(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	runtime := &closeRecoveryRuntime{}
	sessions, err := session.NewService(store, runtime, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	tabs, err := terminal.NewService(t.Context(), store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)), terminal.WithClosePolicy(preferences), storeConversations(t, store))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tabs.Shutdown)
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := session.Record{ID: "sandbox", OwnerID: "owner", ContainerID: "container", Capabilities: []string{}, IdempotencyKey: "sandbox", RequestFingerprint: strings.Repeat("c", 64), Status: session.StateFailed, LaunchMode: session.LaunchHeadless, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("sandbox", now), CreatedAt: now, UpdatedAt: now}
	if outcome, e := store.InsertSessionIntent(t.Context(), record, 0); e != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert=%s %v", outcome, e)
	}
	return store, tabs, preferences, runtime, record
}

func TestLastTabRecoveryCompletesPersistedDeleteAndRespectsLaterPreference(t *testing.T) {
	store, tabs, preferences, runtime, record := closeRecoveryFixture(t)
	revision, err := preferences.ClosePreferenceRevision(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	op, err := tabs.CloseHeadless(t.Context(), "owner", record.ID, "original-key")
	if err != nil || op.State != terminal.CloseQuestion {
		t.Fatalf("question=%+v %v", op, err)
	}
	op.State, op.Answer, op.PreferenceRevision = terminal.CloseDeleting, terminal.AnswerDeleteAndRemember, revision
	if err = store.SaveTabClose(t.Context(), op); err != nil {
		t.Fatal(err)
	}
	// The account change occurs after acceptance and wins over recovered consent.
	if err = preferences.SetDeleteOnLastTab(t.Context(), "owner", nil, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); tabs.RunCloseRecovery(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		got, e := store.LoadTabClose(t.Context(), op.ID)
		if e == nil && got.State == terminal.CloseDeleted {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("recovered=%+v %v", got, e)
		case <-ticker.C:
		}
	}
	cancel()
	<-done
	persisted, e := store.SessionByID(t.Context(), record.ID)
	if e != nil || persisted.Status != session.StateDeleted || runtime.deletes.Load() != 1 || runtime.agentCalls.Load() != 0 {
		t.Fatalf("delete lifecycle=%+v %v calls=%d/%d", persisted, e, runtime.deletes.Load(), runtime.agentCalls.Load())
	}
	enabled, e := preferences.DeleteOnLastTab(t.Context(), "owner")
	if e != nil || enabled {
		t.Fatalf("stale remember overrode account change: %v %v", enabled, e)
	}
	replay, e := tabs.AnswerClose(t.Context(), "owner", record.ID, op.ID, string(terminal.AnswerDeleteAndRemember))
	if e != nil || replay.State != terminal.CloseDeleted || runtime.deletes.Load() != 1 {
		t.Fatalf("replay=%+v %v deletes=%d", replay, e, runtime.deletes.Load())
	}
}

func TestAutomaticLastTabDeletionCompletesWithoutUnresponsiveGuest(t *testing.T) {
	store, tabs, preferences, runtime, record := closeRecoveryFixture(t)
	if err := preferences.SetDeleteOnLastTab(t.Context(), "owner", nil, true); err != nil {
		t.Fatal(err)
	}
	tab := terminal.Record{ID: "hung-tab", OwnerID: "owner", SessionID: record.ID, Generation: 1, OperationID: "open-tab", RequestFingerprint: strings.Repeat("a", 64), RuntimeIncarnation: "runtime", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64), Title: "Hung tab", LaunchKind: "terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo", Environment: []string{}, State: terminal.StateRunning, Columns: 120, Rows: 32, CreatedAt: record.CreatedAt}
	if ok, err := store.InsertTerminal(t.Context(), tab); err != nil || !ok {
		t.Fatalf("insert=%v %v", ok, err)
	}
	_, op, err := tabs.CloseTab(t.Context(), "owner", tab.ID, "automatic-close", false)
	if err != nil || op.State != terminal.CloseDeleted || op.Question != "" || runtime.deletes.Load() != 1 || runtime.agentCalls.Load() != 0 {
		t.Fatalf("automatic=%+v %v deletes=%d guest=%d", op, err, runtime.deletes.Load(), runtime.agentCalls.Load())
	}
	persisted, err := store.SessionByID(t.Context(), record.ID)
	if err != nil || persisted.Status != session.StateDeleted {
		t.Fatalf("sandbox=%+v %v", persisted, err)
	}
	_, replayed, err := tabs.CloseTab(t.Context(), "owner", tab.ID, "retry", false)
	if err != nil || replayed.ID != op.ID || runtime.deletes.Load() != 1 {
		t.Fatalf("retry=%+v %v deletes=%d", replayed, err, runtime.deletes.Load())
	}
}
