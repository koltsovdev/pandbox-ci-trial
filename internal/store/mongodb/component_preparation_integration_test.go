//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"

	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestComponentCatalogProviderFailureLifecycle(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	var calls atomic.Int64
	denied := atomic.Bool{}
	denied.Store(true)
	tag := func(version string) map[string]any {
		return map[string]any{"name": version, "digest": "sha256:" + strings.Repeat("a", 64), "images": []map[string]string{{"os": "linux", "architecture": "amd64", "digest": "sha256:" + strings.Repeat("b", 64)}}}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest"):
			json.NewEncoder(w).Encode(tag("latest"))
		case strings.HasSuffix(r.URL.Path, "/8.0.4"):
			json.NewEncoder(w).Encode(tag("8.0.4"))
		case r.URL.Query().Get("page") == "2":
			if denied.Load() {
				http.Error(w, "permission denied", 403)
			} else {
				json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "next": nil})
			}
		default:
			json.NewEncoder(w).Encode(map[string]any{"results": []any{tag("8.0.4")}, "next": "?page=2"})
		}
	}))
	defer server.Close()
	cfg := tools.ServiceConfig{BaseImage: "base", Platform: "linux/amd64"}
	key := cfg.ComponentKey("services", "mongo")
	now := time.Now().UTC().Truncate(time.Millisecond)
	managerA, _ := tools.NewCatalogService(s, cfg)
	second, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(context.Background())
	managerB, _ := tools.NewCatalogService(second, cfg)
	for range 10 {
		for _, manager := range []*tools.Service{managerA, managerB} {
			read, err := manager.SearchComponentVersions(ctx, "services", "mongo", "", 1, 20)
			if err != nil || read.LatestVersion != nil {
				t.Fatalf("cold read=%+v,%v", read, err)
			}
		}
	}
	if calls.Load() != 0 {
		t.Fatal("cold GET performed provider I/O")
	}
	if _, err := managerA.RequestComponentVersions(ctx, "services", "mongo", tools.CatalogRequest{Action: "ensure"}); err != nil {
		t.Fatal(err)
	}
	adapter := tools.ServiceImageResolver{Endpoint: server.URL}
	execute := func(store *Store, at time.Time) {
		t.Helper()
		claim := claimCatalog(t, store, ctx, key, "worker", at)
		chunk, err := adapter.DiscoverComponentChunk(ctx, claim, at)
		if err != nil {
			var typed *tools.ProviderError
			if !errors.As(err, &typed) {
				t.Fatal(err)
			}
			chunk.Failure = &typed.Failure
		}
		if ok, err := store.PublishComponentCatalogChunk(ctx, claim, chunk, at); err != nil || !ok {
			t.Fatalf("worker publish=%v,%v", ok, err)
		}
	}
	execute(s, now)
	execute(s, now)
	baselineCalls := calls.Load()
	state := readCatalog(t, s, ctx, key)
	if state.Refresh.Phase != tools.CatalogFailed || state.Latest == nil || len(state.Releases) != 1 || state.Refresh.Failure.HTTPStatus != 403 {
		t.Fatalf("failure state=%+v", state)
	}
	for range 20 {
		for _, manager := range []*tools.Service{managerA, managerB} {
			read, err := manager.SearchComponentVersions(ctx, "services", "mongo", "Mongo 8", 1, 20)
			if err != nil || len(read.Versions) != 1 || read.Total != nil || !read.Fresh || read.Refresh.Failure.Code != "upstream_denied" {
				t.Fatalf("saved read=%+v,%v", read, err)
			}
			if _, err := manager.RequestComponentVersions(ctx, "services", "mongo", tools.CatalogRequest{Action: "ensure"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls.Load() != baselineCalls {
		t.Fatalf("reads/ensures restarted HTTP scan: %d -> %d", baselineCalls, calls.Load())
	}
	if state.Refresh.NextAttemptAt != nil {
		t.Fatalf("permanent 403 retained an automatic retry deadline: %+v", state.Refresh)
	}
	denied.Store(false)
	if state.Refresh.RetryAt() == nil {
		t.Fatal("permanent failure lost explicit Retry cooldown")
	}
	retryAt := *state.Refresh.RetryAt()
	requestCatalog(t, second, ctx, key, tools.CatalogRequest{Action: "retry", ExpectedGeneration: state.Refresh.Generation}, retryAt)
	execute(second, retryAt)
	recovered := readCatalog(t, second, ctx, key)
	if !recovered.Complete || recovered.Refresh.Phase != tools.CatalogIdle || recovered.Latest.Release.Version != "8.0.4" {
		t.Fatalf("recovery=%+v", recovered)
	}
	t.Logf("component-provider-http-lifecycle: PASS; two managers, 20 cold GET=0 HTTP; 40 saved GET+40 ensure=0 extra HTTP; page2 recovery total HTTP=%d", calls.Load())
}

func TestComponentCatalogFairSourceScheduling(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	a := tools.ServiceConfig{}.ComponentKey("services", "mongo")
	b := tools.ServiceConfig{}.ComponentKey("services", "redis")
	requestCatalog(t, s, ctx, a, tools.CatalogRequest{Action: "ensure"}, now)
	first := claimCatalog(t, s, ctx, a, "worker", now)
	requestCatalog(t, s, ctx, b, tools.CatalogRequest{Action: "ensure"}, now.Add(time.Millisecond))
	if ok, err := s.PublishComponentCatalogChunk(ctx, first, tools.CatalogChunk{Continuation: tools.CatalogContinuation{Page: 1}}, now.Add(time.Second)); err != nil || !ok {
		t.Fatal(err)
	}
	// Persist last-served at checkpoint, so a young demand wins the next slot.
	second := claimCatalog(t, s, ctx, b, "worker", now.Add(2*time.Second))
	if second.Key.ID != "redis" {
		t.Fatalf("100-page optional scan starved younger demand: %s", second.Key.ID)
	}
}

func TestComponentCatalogLostAcknowledgements(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	fail := func(command string) {
		t.Helper()
		err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{"failCommands": bson.A{command}, "writeConcernError": bson.M{"code": 64, "errmsg": "lost acknowledgement fixture"}}}}).Err()
		if err != nil {
			t.Fatalf("enableTestCommands is required for real lost-ack coverage: %v", err)
		}
	}
	t.Cleanup(func() {
		_ = s.client.Database("admin").RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	key := tools.ServiceConfig{}.ComponentKey("tools", "go")
	fail("insert")
	created := requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, now)
	if created.Refresh.Generation != 1 {
		t.Fatal("lost insert acknowledgement duplicated generation")
	}
	claim := claimCatalog(t, s, ctx, key, "worker", now)
	release := tools.ComponentRelease{Version: "1.19.13"}
	fail("update")
	ok, err := s.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Continuation: tools.CatalogContinuation{Releases: []tools.ComponentRelease{release}}, Complete: true}, now)
	if err != nil || !ok {
		t.Fatalf("lost publication ack=%v,%v", ok, err)
	}
	if readCatalog(t, s, ctx, key).Revision != 1 {
		t.Fatal("publication replay incremented revision")
	}
	t.Log("component-catalog-lost-ack: PASS; real Mongo writeConcernError after committed insert/update joined original operation")
}

func TestArtifactLocalFailureBudgetSurvivesRestart(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC()
	a := tools.Artifact{BuildKey: strings.Repeat("7", 64), Tool: "gitlab-cli", Version: "1.116.0", SourceIdentity: "immutable", SourceURL: "https://example.invalid/tool", Integrity: strings.Repeat("a", 64), Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Status: tools.ArtifactQueued}
	_, _, err := s.EnsureArtifact(ctx, a, 4)
	if err != nil {
		t.Fatal(err)
	}
	var firstDeadline time.Time
	for i := int64(1); i <= 3; i++ {
		claim, ok, err := s.claimLegacyImageFixture(ctx, "worker", time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim %d=%v,%v", i, ok, err)
		}
		if i == 1 {
			firstDeadline = claim.CycleDeadline
		}
		if firstDeadline.IsZero() || !claim.CycleDeadline.Equal(firstDeadline) {
			t.Fatalf("claim %d changed the first deadline: %v, want %v", i, claim.CycleDeadline, firstDeadline)
		}
		active, ok, err := s.StartArtifactExecution(ctx, claim, now)
		if err != nil || !ok || active.ExecutionAttempts != i || !active.CycleDeadline.Equal(firstDeadline) {
			t.Fatalf("execution %d=%+v,%v", i, active, err)
		}
		if ok, err := s.AdvanceArtifact(ctx, a.BuildKey, "worker", active.Generation, tools.ArtifactBuilding, "publishing"); err != nil || !ok {
			t.Fatal(err)
		}
		if ok, err := s.AdvanceArtifact(ctx, a.BuildKey, "worker", active.Generation-1, tools.ArtifactBuilding, "ready"); err != nil || ok {
			t.Fatal("stale progress accepted")
		}
		failure := tools.Failure{Class: tools.FailureInfrastructure, Code: "engine_unavailable", Stage: "publishing", Message: "Image storage is unavailable."}
		if ok, err := s.RecordArtifactFailure(ctx, a.BuildKey, "worker", active.Generation, failure); err != nil || !ok {
			t.Fatal(err)
		}
		saved, err := s.Artifact(ctx, a.BuildKey)
		if err != nil || saved.ExecutionAttempts != i || saved.BuildFailureCount != 0 || saved.InfrastructureRetries != i || !saved.CycleDeadline.Equal(firstDeadline) {
			t.Fatalf("persisted budget=%+v,%v", saved, err)
		}
		if i == 3 && saved.Status != tools.ArtifactFailed {
			t.Fatal("registry failure retries forever")
		}
		if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"next_attempt_at": time.Unix(0, 0)}}); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			restarted, err := Open(ctx, uri)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close(context.Background())
			s = restarted
		}
	}
	if _, ok, err := s.claimLegacyImageFixture(ctx, "new-worker", time.Minute); err != nil || ok {
		t.Fatal("exhausted artifact executed after restart")
	}
	failed, _ := s.Artifact(ctx, a.BuildKey)
	if ok, err := s.CompleteArtifactCleanup(ctx, a.BuildKey, failed.Generation); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := s.RetryArtifact(ctx, a.BuildKey, failed.Generation, "retry", 4); !errors.Is(err, tools.ErrLegacyImageRetry) {
		t.Fatalf("exhausted legacy artifact was accepted for new work: %v", err)
	}
	t.Log("artifact-local-failure-budget: PASS; restart preserved exact execution budget and rejected fresh legacy image work")
}

func TestArtifactDeadlineFencesSuccessfulPublication(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	artifact := tools.Artifact{BuildKey: strings.Repeat("c", 64), Tool: "gitlab-cli", Version: "1.0.0", SourceIdentity: "frozen", SourceURL: "https://example.invalid/release", Integrity: strings.Repeat("a", 64), Platform: tools.DefaultPlatform, BaseImage: "base", RecipeRevision: tools.CurrentRecipeRevision, Status: tools.ArtifactQueued}
	if _, _, err := s.EnsureArtifact(ctx, artifact, 2); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.claimLegacyImageFixture(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	// Each failpoint executes the write, then loses its acknowledgement.
	lostAck := func(command string) {
		t.Helper()
		err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{"failCommands": bson.A{command}, "writeConcernError": bson.M{"code": 64, "errmsg": "lost artifact acknowledgement"}}}}).Err()
		if err != nil {
			t.Fatal(err)
		}
	}
	lostAck("update")
	if ok, err := s.AdvanceArtifact(ctx, artifact.BuildKey, "worker", claimed.Generation, tools.ArtifactBuilding, "dependency_check"); err != nil || !ok {
		t.Fatalf("progress lost ack: %v %v", ok, err)
	}
	proof := tools.ArtifactEvidence{SchemaVersion: tools.CapabilityEvidenceVersion, Image: "sha256:" + strings.Repeat("d", 64), LocalImage: localTestImage("sha256:" + strings.Repeat("d", 64)), BuildKey: artifact.BuildKey, Tool: artifact.Tool, Version: artifact.Version, SourceIdentity: artifact.SourceIdentity, SourceIntegrity: artifact.Integrity, Platform: artifact.Platform, BaseImage: artifact.BaseImage, RecipeRevision: artifact.RecipeRevision}
	evidence, _ := json.Marshal(proof)
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": artifact.BuildKey}, bson.M{"$set": bson.M{"cycle_deadline": time.Now().Add(-time.Second)}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.CompleteArtifact(ctx, artifact.BuildKey, "worker", claimed.Generation, proof.Image, string(evidence)); err != nil || ok {
		t.Fatalf("publication after deadline: %v %v", ok, err)
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": artifact.BuildKey}, bson.M{"$set": bson.M{"cycle_deadline": time.Now().Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Artifact(ctx, artifact.BuildKey)
	lostAck("update")
	if ok, err := s.CompleteArtifact(ctx, artifact.BuildKey, "worker", claimed.Generation, proof.Image, string(evidence)); err != nil || !ok {
		t.Fatal(err)
	}
	after, _ := s.Artifact(ctx, artifact.BuildKey)
	if after.Progress.Revision <= before.Progress.Revision || after.Progress.Stage != "ready" {
		t.Fatal("Ready lost terminal progress transition")
	}
}
