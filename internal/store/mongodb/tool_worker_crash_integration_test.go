//go:build integration

package mongodb

import (
	"context"

	"encoding/json"
	"errors"
	"fmt"

	"os"

	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	toolWorkerCrashChild      = "PANDBOX_TOOL_WORKER_CRASH_CHILD"
	managedSolveCrashBoundary = "managed_solve_in_flight"
)

func TestArtifactCleanupBackoffDoesNotStarveOtherArtifacts(t *testing.T) {
	if os.Getenv("PANDBOX_TOOL_WORKER_CRASH_TESTS") != "1" {
		t.Skip("extended tool-worker crash tests are disabled")
	}
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		t.Fatal("MONGO_TEST_URI is required")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store := openToolWorkerStore(t, uri)
	defer store.Close(context.Background())
	ctx := context.Background()

	keys := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	for _, key := range keys {
		artifact := toolWorkerCrashArtifact("cleanup-fairness-" + key[:1])
		artifact.BuildKey = key
		if _, created, err := store.EnsureArtifact(ctx, artifact, 1); err != nil || !created {
			t.Fatalf("seed artifact %s: created=%t err=%v", key[:1], created, err)
		}
		for generation := int64(1); generation <= 3; generation++ {
			claimed, ok, err := store.claimLegacyImageFixture(ctx, "cleanup-worker", time.Minute)
			if err != nil || !ok || claimed.BuildKey != key {
				t.Fatalf("claim artifact %s generation %d: claimed=%+v ok=%t err=%v", key[:1], generation, claimed, ok, err)
			}
			if applied, err := store.FailArtifact(ctx, key, claimed.Claimant, claimed.Generation, "immutable build failure "+key[:1]); err != nil || !applied {
				t.Fatalf("fail artifact %s generation %d: applied=%t err=%v", key[:1], generation, applied, err)
			}
			if generation < 3 {
				if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"next_attempt_at": time.Unix(0, 0).UTC()}}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	cleaner := &selectiveArtifactCleaner{blockedKey: keys[0], blocked: true, calls: map[string]int{}}
	firstWorker := newToolWorkerForCrashTest(t, store, cleaner)
	if err := firstWorker.MaintainArtifacts(ctx); err == nil {
		t.Fatal("blocked artifact cleanup unexpectedly succeeded")
	}
	deferred, err := store.Artifact(ctx, keys[0])
	if err != nil || deferred.Status != tools.ArtifactFailed || deferred.Generation != 3 || deferred.CleanupAttempts != 1 || deferred.CleanupNextAttemptAt == nil || deferred.Failure != "immutable build failure a" {
		t.Fatalf("deferred artifact A=%+v err=%v", deferred, err)
	}

	replacement := newToolWorkerForCrashTest(t, store, cleaner)
	if err := replacement.MaintainArtifacts(ctx); err != nil {
		t.Fatal(err)
	}
	cleanedB, err := store.Artifact(ctx, keys[1])
	if err != nil || cleanedB.Status != tools.ArtifactFailed || cleanedB.Generation != 3 || cleanedB.CleanupPending || cleanedB.Failure != "immutable build failure b" || cleaner.calls[keys[1]] != 1 {
		t.Fatalf("healthy artifact B was starved: artifact=%+v calls=%d err=%v", cleanedB, cleaner.calls[keys[1]], err)
	}
	if cleaner.calls[keys[0]] != 1 {
		t.Fatalf("persisted backoff was ignored after worker replacement: A calls=%d", cleaner.calls[keys[0]])
	}

	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": keys[0]}, bson.M{"$set": bson.M{"cleanup_next_attempt_at": time.Unix(0, 0).UTC()}}); err != nil {
		t.Fatal(err)
	}
	cleaner.blocked = false
	if err := replacement.MaintainArtifacts(ctx); err != nil {
		t.Fatal(err)
	}
	cleanedA, err := store.Artifact(ctx, keys[0])
	if err != nil || cleanedA.Status != tools.ArtifactFailed || cleanedA.Generation != 3 || cleanedA.CleanupPending || cleanedA.Failure != "immutable build failure a" || cleaner.calls[keys[0]] != 2 || cleaner.buildCalls != 0 {
		t.Fatalf("artifact A recovery changed build result: artifact=%+v cleanup_calls=%d build_calls=%d err=%v", cleanedA, cleaner.calls[keys[0]], cleaner.buildCalls, err)
	}
	if applied, err := store.DeferArtifactCleanup(ctx, keys[0], 3, 1, time.Second, "late cleanup error"); err != nil || applied {
		t.Fatalf("late cleanup failure resurrected completed intent: applied=%t err=%v", applied, err)
	}
}

type selectiveArtifactCleaner struct {
	blockedKey string
	blocked    bool
	calls      map[string]int
	buildCalls int
}

func (b *selectiveArtifactCleaner) Build(context.Context, tools.Artifact) (string, string, error) {
	b.buildCalls++
	return "", "", errors.New("build must not run during failed-artifact cleanup")
}

func (b *selectiveArtifactCleaner) CleanupArtifactResources(_ context.Context, artifact tools.Artifact) error {
	b.calls[artifact.BuildKey]++
	if artifact.BuildKey == b.blockedKey && b.blocked {
		return errors.New("container-specific cleanup failure")
	}
	return nil
}

type toolWorkerProvider struct{}

func (toolWorkerProvider) Tool() string { return "codex" }
func (toolWorkerProvider) Discover(context.Context) ([]tools.Release, string, error) {
	return nil, "", nil
}

func ciToolImageLabels() map[string]string {
	labels := map[string]string{}
	if raw := os.Getenv("PANDBOX_RESOURCE_LABELS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			panic(fmt.Sprintf("decode PANDBOX_RESOURCE_LABELS: %v", err))
		}
	}
	return labels
}

func toolWorkerCrashArtifact(suffix string) tools.Artifact {
	release := tools.Release{Tool: "codex", Version: "0.153.1", SourceIdentity: "npm:codex-0.153.1:" + suffix, SourceURL: "https://example.invalid/codex.tgz", Integrity: "sha512-source"}
	config := tools.ServiceConfig{BaseImage: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64", RecipeRevision: tools.CurrentRecipeRevision}
	return tools.Artifact{BuildKey: tools.BuildKey(release, config), Tool: release.Tool, Version: release.Version, SourceIdentity: release.SourceIdentity, SourceURL: release.SourceURL, Integrity: release.Integrity, Platform: config.Platform, BaseImage: config.BaseImage, RecipeRevision: config.RecipeRevision, Priority: 100, Status: tools.ArtifactQueued}
}

func openToolWorkerStore(t *testing.T, uri string) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func newToolWorkerForCrashTest(t *testing.T, repository tools.WorkerRepository, builder any) *tools.Worker {
	t.Helper()
	worker, err := tools.NewWorker(repository, []tools.ReleaseProvider{toolWorkerProvider{}}, builder, tools.WorkerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

type toolWorkerCrashBuilder struct{}

func (toolWorkerCrashBuilder) Build(_ context.Context, artifact tools.Artifact) (string, string, error) {
	image := "sha256:" + strings.Repeat("d", 64)
	verified := tools.CapabilityResult{Status: tools.CapabilityVerified}
	proof := tools.ArtifactEvidence{
		SchemaVersion: tools.CapabilityEvidenceVersion,
		LocalImage:    localTestImage(image), Image: image,
		BuildKey: artifact.BuildKey, Platform: artifact.Platform,
		BaseImage: artifact.BaseImage, RecipeRevision: artifact.RecipeRevision,
		SourceIdentity: artifact.SourceIdentity, SourceIntegrity: artifact.Integrity,
		BuildInputDigest: artifact.BuildInputDigest, Tool: artifact.Tool, Version: artifact.Version,
		ProbeProfile: tools.CodexProbeProfileV3,
		Codex: &tools.CodexCapabilityReport{
			ManagedExec: verified, PlainTUI: verified, AppServer: verified, AuthOwner: verified,
			Observer: tools.CapabilityResult{Status: tools.CapabilityVerified, AdapterContract: tools.CodexObserverContractV1, MetadataProvider: tools.CodexObserverProviderV1},
		},
	}
	evidence, _ := json.Marshal(proof)
	return image, string(evidence), nil
}
