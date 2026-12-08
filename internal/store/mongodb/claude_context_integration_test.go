//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLatestClaudeWindowIsOwnerAndModelScopedAndIndexed(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		t.Skip("MONGO_TEST_URI unavailable")
	}
	uri, database := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close(context.Background()) }()
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i, tc := range []struct {
		id, owner, model, kind string
		window                 int64
	}{
		{"old", "owner", "main", "claude", 200000},
		{"latest-a", "owner", "main", "claude", 500000},
		{"latest-b", "owner", "main", "claude", 1000000},
		{"other-owner", "another", "main", "claude", 200000},
		{"other-model", "owner", "other", "claude", 200000},
		{"codex", "owner", "main", "codex", 200000},
		{"missing-window", "owner", "main", "claude", 0},
		{"invalid-window", "owner", "main", "claude", -1},
		{"unknown-provider", "owner", "main", "claude", 1500000},
		{"alias", "owner", "fable", "claude", 1000000},
	} {
		created := now.Add(time.Duration(i) * time.Second)
		if tc.id == "latest-b" {
			created = now.Add(time.Second)
		} // Stable ID tie-break.
		record := execution.Record{ID: tc.id, OwnerID: tc.owner, SessionID: tc.id, IdempotencyKey: tc.id, SpecFingerprint: strings.Repeat("a", 64), Status: execution.StateCanceled, Argv: []string{"true"}, Environment: []string{}, WorkingDir: "/workspace/repo", CreatedAt: created, Agent: &execution.AgentAnnotation{Kind: tc.kind, Model: tc.model}}
		if tc.window != 0 {
			window := tc.window
			record.ClaudeContext = &execution.ClaudeContext{Model: "provider-" + tc.model, Window: &window}
			if tc.id == "alias" {
				record.ClaudeContext.Model = "claude-fable-5[1m]"
			}
			if tc.id == "unknown-provider" {
				record.ClaudeContext.Model = ""
			}
		}
		if inserted, err := store.InsertExecution(ctx, record); err != nil || !inserted {
			t.Fatal(inserted, err)
		}
	}
	for _, tc := range []struct {
		owner, model string
		window       int64
	}{
		{"owner", "main", 1000000}, {"another", "main", 200000}, {"owner", "other", 200000}, {"absent", "main", 0}, {"owner", "new-model", 0},
	} {
		hint, err := store.LatestClaudeWindow(ctx, tc.owner, tc.model)
		if err != nil {
			t.Fatal(err)
		}
		if tc.window == 0 {
			if hint != nil {
				t.Fatal(hint)
			}
			continue
		}
		if hint == nil || hint.Model != "provider-"+tc.model || hint.Window != tc.window {
			t.Fatalf("%+v: hint=%+v", tc, hint)
		}
	}
	alias, err := store.LatestClaudeWindow(ctx, "owner", "fable")
	if err != nil || alias == nil || alias.Model != "claude-fable-5[1m]" || alias.Window != 1000000 {
		t.Fatalf("alias provider evidence = %+v, %v", alias, err)
	}
	var plan bson.M
	err = store.database.RunCommand(ctx, bson.D{{Key: "explain", Value: bson.D{
		{Key: "find", Value: ExecutionsCollection}, {Key: "filter", Value: claudeWindowFilter("owner", "main")},
		{Key: "sort", Value: bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}},
		{Key: "hint", Value: claudeWindowIndex}, {Key: "limit", Value: 1},
	}}, {Key: "verbosity", Value: "executionStats"}}).Decode(&plan)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(plan)
	if !strings.Contains(string(encoded), `"IXSCAN"`) || strings.Contains(string(encoded), `"COLLSCAN"`) || strings.Contains(string(encoded), `"SORT"`) {
		t.Fatalf("window lookup must use an ordered index: %s", encoded)
	}
}
