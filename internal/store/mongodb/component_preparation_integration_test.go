//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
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

// Older workers recorded Docker Hub's anonymous pagination ceiling as a
// permanent upstream_denied at page 11 and kept the cursor there. The due
// refresh resumes that cursor and completes once from the saved pages.
func TestComponentCatalogHistoryCeilingDenialHeals(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	const base = "/v2/repositories/library/postgres/tags"
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, strings.TrimPrefix(r.URL.Path, base)+"?"+r.URL.Query().Get("page"))
		mu.Unlock()
		tag := func(version string) map[string]any {
			return map[string]any{"name": version, "digest": digest("a"), "images": []map[string]string{{"os": "linux", "architecture": "amd64", "digest": digest("b")}}}
		}
		switch {
		case r.URL.Path == base+"/latest":
			_ = json.NewEncoder(w).Encode(tag("latest"))
		case r.URL.Path == base+"/18.1":
			_ = json.NewEncoder(w).Encode(tag("18.1"))
		case r.URL.Path == base && r.URL.Query().Get("page") == "11":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"pagination offset too large for anonymous requests; sign in to page further","errinfo":{}}`))
		default:
			http.Error(w, "unexpected request", http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	key := tools.ServiceConfig{Platform: "linux/amd64"}.ComponentKey("services", "postgres")
	release := func(version, index string) tools.ComponentRelease {
		return tools.ComponentRelease{Version: version, Backend: "docker", SourceIdentity: "docker.io/library/postgres@" + digest(index), IndexDigest: digest(index), PlatformDigest: digest("b")}
	}
	saved := []tools.ComponentRelease{release("18.1", "a")}
	visited := []string{server.URL + base + "?page_size=100&page=1&ordering=last_updated"}
	for page := 1; page <= 10; page++ {
		saved = append(saved, release(fmt.Sprintf("17.%d", page), fmt.Sprint(page%10)))
		if page > 1 {
			visited = append(visited, fmt.Sprintf("%s%s?ordering=last_updated&page=%d&page_size=100", server.URL, base, page))
		}
	}
	saved, err := tools.MergeComponentReleases(nil, saved)
	if err != nil {
		t.Fatal(err)
	}
	alias := release("latest", "a")
	now := time.Now().UTC().Truncate(time.Millisecond)
	failedAt := now.Add(-3 * time.Hour)
	// An exact pin outside the newest window was saved by its own lookup.
	pinned := release("12.22", "c")
	requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure", Exact: "12.22"}, failedAt.Add(-time.Hour))
	exact := claimCatalog(t, s, ctx, key, "exact-worker", failedAt.Add(-time.Hour))
	if ok, err := s.PublishComponentCatalogChunk(ctx, exact, tools.CatalogChunk{Releases: []tools.ComponentRelease{pinned}, Complete: true, ExactOnly: true}, failedAt.Add(-time.Hour)); err != nil || !ok {
		t.Fatalf("exact publish=%v,%v", ok, err)
	}
	// Publish the stuck shape exactly as an older worker did: ten pages, an
	// expired Latest, and the page-11 denial as a permanent failure.
	requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, failedAt)
	older := claimCatalog(t, s, ctx, key, "older-worker", failedAt)
	stuckChunk := tools.CatalogChunk{
		Latest:       &tools.ComponentLatest{Release: saved[0], ObservedAt: failedAt.Add(-6 * time.Second), ValidUntil: failedAt.Add(-6*time.Second + tools.CatalogObservationTTL)},
		Continuation: tools.CatalogContinuation{Page: 10, Next: fmt.Sprintf("%s%s?ordering=last_updated&page=11&page_size=100", server.URL, base), Visited: visited, Releases: saved, LatestAlias: &alias, AliasObservedAt: failedAt},
		Failure:      &tools.CatalogFailure{Provider: key.Source, Code: "upstream_denied", Stage: "discovery", Page: 11, HTTPStatus: http.StatusForbidden, Message: "The version provider rejected the refresh. Saved versions remain available."},
	}
	if ok, err := s.PublishComponentCatalogChunk(ctx, older, stuckChunk, failedAt); err != nil || !ok {
		t.Fatalf("stuck publish=%v,%v", ok, err)
	}
	stuck := readCatalog(t, s, ctx, key)
	latest := environment.Selector{Kind: environment.SelectLatest}
	if stuck.Refresh.Phase != tools.CatalogFailed || stuck.Refresh.NextAttemptAt != nil || stuck.Refresh.Continuation.Page != 10 || stuck.Fresh(now) {
		t.Fatalf("stuck shape=%+v", stuck.Refresh)
	}
	if _, _, err := tools.ResolveComponentSelector(stuck, latest, now); err == nil || errors.Is(err, tools.ErrCatalogPending) {
		t.Fatalf("stuck catalog resolved: %v", err)
	}
	// The worker asks for a refresh when the observation is due; the store
	// resumes the saved cursor instead of rescanning from page 1.
	observation := stuck.ForSelector(latest)
	if !observation.Refresh.ScheduledRefreshDue(now) {
		t.Fatal("stuck denial is not due")
	}
	queued := requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "refresh", ExpectedGeneration: observation.Refresh.Generation}, now)
	if queued.Refresh.Phase != tools.CatalogQueued || queued.Refresh.Generation != stuck.Refresh.Generation+1 || queued.Refresh.Continuation.Page != 10 || queued.Refresh.Continuation.Next != stuckChunk.Continuation.Next {
		t.Fatalf("refresh did not resume: %+v", queued.Refresh)
	}
	claim := claimCatalog(t, s, ctx, key, "worker", now)
	chunk, err := tools.ServiceImageResolver{Endpoint: server.URL, Client: server.Client()}.DiscoverComponentChunk(ctx, claim, now)
	if err != nil || !chunk.Complete || !chunk.Continuation.HistoryLimited {
		t.Fatalf("resumed chunk=%+v err=%v", chunk, err)
	}
	if ok, err := s.PublishComponentCatalogChunk(ctx, claim, chunk, now); err != nil || !ok {
		t.Fatalf("publish=%v,%v", ok, err)
	}
	healed := readCatalog(t, s, ctx, key)
	if healed.Refresh.Phase != tools.CatalogIdle || !healed.Complete || !healed.HistoryLimited || healed.Refresh.Failure != nil || healed.Refresh.Failures != 0 || len(healed.Releases) != len(saved)+1 {
		t.Fatalf("healed phase=%s complete=%t limited=%t failure=%+v failures=%d releases=%d", healed.Refresh.Phase, healed.Complete, healed.HistoryLimited, healed.Refresh.Failure, healed.Refresh.Failures, len(healed.Releases))
	}
	// The limited completion kept the exact pin outside the window, and the
	// version search reports the history as incomplete.
	if got, _, err := tools.ResolveComponentSelector(healed, environment.Selector{Kind: environment.SelectExact, Version: "12.22"}, now); err != nil || got.IndexDigest != pinned.IndexDigest {
		t.Fatalf("exact pin after limited completion=%+v,%v", got, err)
	}
	service, err := tools.NewCatalogService(s, tools.ServiceConfig{BaseImage: "base", Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	search, err := service.SearchComponentVersions(ctx, "services", "postgres", "12.22", 1, 20)
	if err != nil || search.Complete || search.Total != nil || len(search.Versions) != 1 {
		t.Fatalf("version search=%+v,%v", search, err)
	}
	if got, _, err := tools.ResolveComponentSelector(healed, latest, now); err != nil || got.Version != "18.1" {
		t.Fatalf("healed resolution=%+v,%v", got, err)
	}
	if again := requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, now); again.Refresh.Generation != healed.Refresh.Generation {
		t.Fatalf("healed catalog queued again: %+v", again.Refresh)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(requests, ",") != "/latest?,/18.1?,/latest?,?11" {
		t.Fatalf("requests=%v", requests)
	}
	t.Log("component-history-ceiling-heal: PASS; stuck page-11 denial resumed once; 4 provider requests; catalog complete with Latest")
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
