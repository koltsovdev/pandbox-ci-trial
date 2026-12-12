//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestArtifactCleanupBlocksTerminally covers the
// production shape: a failed artifact with an unresolved attempt and a huge
// historic cleanup counter becomes terminal and leaves the cleanup queue.
func TestArtifactCleanupBlocksTerminally(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	key := strings.Repeat("7", 64)
	artifact := tools.Artifact{BuildKey: key, Tool: "codex", Version: "7.7.7", SourceIdentity: "npm:7.7.7", SourceURL: "https://example.invalid/codex.tgz", Integrity: "sha512-seven", Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Priority: 10, Status: tools.ArtifactQueued}
	if _, _, err := store.EnsureArtifact(ctx, artifact, 2); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim=%t %v", ok, err)
	}
	failure := tools.Failure{Class: tools.FailureCompatibility, Code: "workspace_command_failed", Stage: "workspace_verification", Message: "probe failed"}
	if applied, err := store.RecordArtifactFailure(ctx, key, "worker", claimed.Generation, failure); err != nil || !applied {
		t.Fatalf("failure=%t %v", applied, err)
	}
	attempt := bson.M{"id": strings.Repeat("a", 64), "locator": "pandbox-artifact:" + strings.Repeat("a", 64), "engine_id": "engine", "generation": claimed.Generation, "claimant": "worker", "dispatched": true, "finished": false}
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"cleanup_attempts": int64(49_600), "attempt": attempt, "updated_at": time.Now().Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.ArtifactCleanupCandidate(ctx); err != nil || !found {
		t.Fatalf("pending cleanup not offered: %t %v", found, err)
	}
	if blocked, err := store.BlockArtifactCleanup(ctx, tools.Artifact{BuildKey: key, Generation: claimed.Generation, CleanupAttempts: 1}, "stale"); err != nil || blocked {
		t.Fatalf("stale attempt count blocked cleanup: %t %v", blocked, err)
	}
	if blocked, err := store.BlockArtifactCleanup(ctx, tools.Artifact{BuildKey: key, Generation: claimed.Generation, CleanupAttempts: 49_600}, "interrupted build outcome remains uncertain"); err != nil || !blocked {
		t.Fatalf("block=%t %v", blocked, err)
	}
	if blocked, err := store.BlockArtifactCleanup(ctx, tools.Artifact{BuildKey: key, Generation: claimed.Generation, CleanupAttempts: 49_600}, "again"); err != nil || blocked {
		t.Fatalf("repeated block applied: %t %v", blocked, err)
	}
	stored, err := store.Artifact(ctx, key)
	if err != nil || stored.Status != tools.ArtifactFailed || stored.CleanupPending || !stored.CleanupBlocked || stored.CleanupBlockedAt == nil || stored.CleanupFailure != "interrupted build outcome remains uncertain" || stored.CleanupNextAttemptAt != nil {
		t.Fatalf("blocked artifact=%+v err=%v", stored, err)
	}
	if _, found, err := store.ArtifactCleanupCandidate(ctx); err != nil || found {
		t.Fatalf("blocked cleanup is still retried: %t %v", found, err)
	}
	if deferred, err := store.DeferArtifactCleanup(ctx, key, claimed.Generation, 49_601, time.Second, "late"); err != nil || deferred {
		t.Fatalf("late defer resurrected blocked cleanup: %t %v", deferred, err)
	}
	if _, err := store.RetryArtifact(ctx, key, claimed.Generation, "retry-after-block", 2); !errors.Is(err, tools.ErrLegacyImageRetry) {
		t.Fatalf("blocked legacy cleanup became fresh image work: %v", err)
	}
}

func TestArtifactCleanupCompletionClosesAttempt(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	for index, withAttempt := range []bool{true, false} {
		key := strings.Repeat(string(rune('5'+index)), 64)
		artifact := tools.Artifact{BuildKey: key, Tool: "codex", Version: "5.5.5", SourceIdentity: "npm:5.5.5", SourceURL: "https://example.invalid/codex.tgz", Integrity: "sha512-five", Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Priority: 10, Status: tools.ArtifactQueued}
		if _, _, err := store.EnsureArtifact(ctx, artifact, 4); err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker", time.Minute)
		if err != nil || !ok || claimed.BuildKey != key {
			t.Fatalf("claim=%+v %t %v", claimed, ok, err)
		}
		failure := tools.Failure{Class: tools.FailureCompatibility, Code: "workspace_command_failed", Stage: "workspace_verification", Message: "probe failed"}
		if applied, err := store.RecordArtifactFailure(ctx, key, "worker", claimed.Generation, failure); err != nil || !applied {
			t.Fatalf("failure=%t %v", applied, err)
		}
		if withAttempt {
			attempt := bson.M{"id": strings.Repeat("a", 64), "locator": "pandbox-artifact:" + strings.Repeat("a", 64), "engine_id": "engine", "generation": claimed.Generation, "claimant": "worker", "dispatched": true, "finished": false}
			if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"attempt": attempt}}); err != nil {
				t.Fatal(err)
			}
		}
		if applied, err := store.CompleteArtifactCleanup(ctx, key, claimed.Generation); err != nil || !applied {
			t.Fatalf("complete=%t %v", applied, err)
		}
		stored, err := store.Artifact(ctx, key)
		if err != nil || stored.CleanupPending || stored.CleanupAttempts != 0 {
			t.Fatalf("completed artifact=%+v err=%v", stored, err)
		}
		if withAttempt != (stored.Attempt != nil) || withAttempt && !stored.Attempt.Finished {
			t.Fatalf("attempt was not closed (or was invented): %+v", stored.Attempt)
		}
	}
}
