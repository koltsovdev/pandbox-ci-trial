//go:build integration

package mongodb

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func TestLastTabHeadlessAnswersAndManifestsSurviveServiceRecreation(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		t.Skip("MONGO_TEST_URI is required")
	}
	uri, name := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, name) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	preferences, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = preferences.Bootstrap(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	runtime := &lastTabSandboxRuntime{}
	sessions, err := session.NewService(store, runtime, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	tabs, err := terminal.NewService(ctx, store, sessions, &terminalOpenBoundaryAgentRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)), terminal.WithClosePolicy(preferences), storeConversations(t, store))
	if err != nil {
		t.Fatal(err)
	}
	defer tabs.Shutdown()
	now := time.Now().UTC()
	create := func(id string) {
		t.Helper()
		record := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("c", 64), Status: session.StateFailed, LaunchMode: session.LaunchHeadless, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
		if result, e := store.InsertSessionIntent(ctx, record, 0); e != nil || result != session.LifecycleApplied {
			t.Fatalf("insert=%s %v", result, e)
		}
	}
	create("headless-one")
	question, err := tabs.CloseHeadless(ctx, "owner", "headless-one", "close-one")
	if err != nil || question.State != "question" {
		t.Fatalf("question=%+v %v", question, err)
	}
	repeated, err := tabs.CloseHeadless(ctx, "owner", "headless-one", "close-one")
	if err != nil || repeated.ID != question.ID {
		t.Fatalf("retry=%+v %v", repeated, err)
	}
	kept, err := tabs.AnswerClose(ctx, "owner", "headless-one", question.ID, "keep")
	if err != nil || kept.State != "kept" {
		t.Fatalf("keep=%+v %v", kept, err)
	}
	question, err = tabs.CloseHeadless(ctx, "owner", "headless-one", "close-two")
	if err != nil || question.State != "question" {
		t.Fatalf("next question=%+v %v", question, err)
	}
	deleted, err := tabs.AnswerClose(ctx, "owner", "headless-one", question.ID, "delete_and_remember")
	if err != nil || deleted.State != "deleted" {
		t.Fatalf("delete=%+v %v", deleted, err)
	}
	enabled, err := preferences.DeleteOnLastTab(ctx, "owner")
	if err != nil || !enabled {
		t.Fatalf("preference=%v %v", enabled, err)
	}
	// A new service reads the persisted preference; force cleanup of a failed
	// sandbox cannot depend on its unavailable close-check.
	create("headless-two")
	recreated, err := terminal.NewService(ctx, store, sessions, &terminalOpenBoundaryAgentRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)), terminal.WithClosePolicy(preferences), storeConversations(t, store))
	if err != nil {
		t.Fatal(err)
	}
	defer recreated.Shutdown()
	automatic, err := recreated.CloseHeadless(ctx, "owner", "headless-two", "close-three")
	if err != nil || automatic.State != "deleted" || automatic.Question != "" {
		t.Fatalf("automatic=%+v %v", automatic, err)
	}
	// Stale observations cannot overwrite the first confirmed close, including
	// when wall time moves backward. The persistence boundary enforces this.
	record := terminal.Record{ID: "closed-tab", OwnerID: "owner", SessionID: "headless-one", Generation: 1, OperationID: "open-tab", RequestFingerprint: strings.Repeat("a", 64), RuntimeIncarnation: "runtime", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64), Title: "Tab", LaunchKind: "terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo", Environment: []string{}, State: terminal.StateEnded, Columns: 120, Rows: 32, CreatedAt: now, ClosedAt: &now}
	if inserted, e := store.InsertTerminal(ctx, record); e != nil || !inserted {
		t.Fatalf("insert terminal=%v %v", inserted, e)
	}
	for _, observed := range []time.Time{now.Add(time.Hour), now.Add(-time.Hour)} {
		if _, e := store.UpdateTerminal(ctx, record.ID, terminal.StateEnded, map[string]any{"closed_at": observed, "title": "$literal-title"}); e != nil {
			t.Fatal(e)
		}
	}
	persistedTab, e := store.TerminalByID(ctx, record.ID)
	if e != nil || !persistedTab.ClosedAt.Equal(now.Truncate(time.Millisecond)) || persistedTab.Title != "$literal-title" {
		t.Fatalf("first close=%+v %v", persistedTab, e)
	}

	manifest := appRuntime.DeletedFiles{ID: "container", InstallationID: "installation", SessionID: "headless-two", EngineID: "engine", DeletedAt: now, ExpiresAt: now.Add(24 * time.Hour), Volumes: []appRuntime.DisposableVolume{{Name: strings.Repeat("a", 64), CreatedAt: "created"}}}
	if _, err = store.RetainDeletedFiles(ctx, manifest); err != nil {
		t.Fatal(err)
	}
	manifest.ExpiresAt = now.Add(48 * time.Hour)
	persisted, err := store.RetainDeletedFiles(ctx, manifest)
	if err != nil || !persisted.ExpiresAt.Equal(now.Add(24*time.Hour).Truncate(time.Millisecond)) {
		t.Fatalf("retention replay=%+v %v", persisted, err)
	}
	confirmed, e := store.ConfirmDeletedFiles(ctx, manifest.ID, now.Add(48*time.Hour))
	if e != nil || !confirmed.DeletionConfirmed || !confirmed.ExpiresAt.Equal(now.Add(72*time.Hour).Truncate(time.Millisecond)) {
		t.Fatalf("confirmed deadline=%+v %v", confirmed, e)
	}
	replay, e := store.ConfirmDeletedFiles(ctx, manifest.ID, now.Add(49*time.Hour))
	if e != nil || !replay.ExpiresAt.Equal(confirmed.ExpiresAt) {
		t.Fatalf("confirmed replay=%+v %v", replay, e)
	}
	manifests, err := store.ListDeletedFiles(ctx, "installation")
	if err != nil || len(manifests) != 1 {
		t.Fatalf("manifests=%+v %v", manifests, err)
	}
}

type lastTabSandboxRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.ProvisioningRuntime
}
