//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func catalogIntegrationStore(t *testing.T) (*Store, context.Context, string) {
	t.Helper()
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, name := isolatedIntegrationURI(t, base)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	s, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()); dropIntegrationDatabase(t, uri, name) })
	return s, ctx, uri
}
func requestCatalog(t *testing.T, s *Store, ctx context.Context, key tools.ComponentCatalogKey, request tools.CatalogRequest, now time.Time) tools.ComponentCatalog {
	t.Helper()
	c, err := s.RequestComponentCatalog(ctx, key, request, now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func claimCatalog(t *testing.T, s *Store, ctx context.Context, key tools.ComponentCatalogKey, worker string, now time.Time) tools.ComponentCatalog {
	t.Helper()
	c, ok, err := s.ClaimComponentCatalog(ctx, worker, key.Source, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim=%v,%v", ok, err)
	}
	return c
}
func readCatalog(t *testing.T, s *Store, ctx context.Context, key tools.ComponentCatalogKey) tools.ComponentCatalog {
	t.Helper()
	c, err := s.ReadComponentCatalog(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func TestComponentCatalogRefreshOwnershipAndRecovery(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	key := tools.ServiceConfig{}.ComponentKey("tools", "go")
	start := make(chan struct{})
	var group sync.WaitGroup
	failures := make(chan error, 16)
	results := make(chan tools.ComponentCatalog, 16)
	for range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			c, err := s.RequestComponentCatalog(ctx, key, tools.CatalogRequest{Action: "ensure"}, now)
			results <- c
			failures <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	for c := range results {
		if c.Refresh.Generation != 1 || !c.Refresh.Deadline.Equal(now.Add(10*time.Minute)) {
			t.Fatalf("duplicate command reset operation: %+v", c.Refresh)
		}
	}
	requestCatalog(t, s, ctx, tools.ServiceConfig{}.ComponentKey("tools", "node"), tools.CatalogRequest{Action: "ensure"}, now)
	owner := claimCatalog(t, s, ctx, key, "first", now)
	if _, ok, err := s.ClaimComponentCatalog(ctx, "second", key.Source, now.Add(time.Second), time.Minute); err != nil || ok {
		t.Fatalf("concurrent source owner=%v,%v", ok, err)
	}
	recovered := claimCatalog(t, s, ctx, key, "second", now.Add(time.Minute))
	if recovered.ID != owner.ID || recovered.Refresh.Generation != owner.Refresh.Generation || recovered.Refresh.Fence <= owner.Refresh.Fence {
		t.Fatalf("recovery reset identity: %+v", recovered)
	}
	release := tools.ComponentRelease{Version: "1.19.13", Backend: "core:go"}
	chunk := tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Continuation: tools.CatalogContinuation{Releases: []tools.ComponentRelease{release}}, Latest: &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)}, Complete: true}
	if ok, err := s.PublishComponentCatalogChunk(ctx, owner, chunk, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("late owner published: %v,%v", ok, err)
	}
	if ok, err := s.PublishComponentCatalogChunk(ctx, recovered, chunk, now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("current owner publication: %v,%v", ok, err)
	}
	t.Log("component-catalog-ownership: PASS; 16 ensures joined generation 1; one source owner; lease recovered; stale publication rejected")
}
func TestCatalogForegroundDemandPrecedesOlderBackground(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC()
	cfg := tools.ServiceConfig{}
	background, foreground := cfg.ComponentKey("tools", "go"), cfg.ComponentKey("tools", "node")
	requestCatalog(t, s, ctx, background, tools.CatalogRequest{Action: "ensure"}, now.Add(-time.Second))
	requestCatalog(t, s, ctx, foreground, tools.CatalogRequest{Action: "ensure", Exact: "22.0.0"}, now)
	p := environment.Profile{ID: "user-catalog-pick", OwnerID: "owner", Name: "User catalog pick", Active: true,
		Revision: 1, Status: "preparing", PreparationRequestedAt: now, Definition: environment.Definition{Tools: []environment.ToolChoice{
			{ID: "node", Selector: environment.Selector{Kind: environment.SelectExact, Version: "22.0.0"}},
		}}}
	if _, err := s.profileCollection().InsertOne(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := claimCatalog(t, s, ctx, foreground, "worker", now); got.ID != foreground.StorageID() {
		t.Fatalf("old background catalog overtook committed user demand: %q", got.Key.ID)
	}
}

func TestComponentCatalogPreservesDataAndRetryDeadline(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	key := tools.ServiceConfig{}.ComponentKey("services", "mongo")
	requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, now)
	claim := claimCatalog(t, s, ctx, key, "first", now)
	release := tools.ComponentRelease{Version: "8.0.4"}
	cursor := tools.CatalogContinuation{Page: 1, Next: "https://fixture.invalid/page2", Visited: []string{"page1"}, Releases: []tools.ComponentRelease{release}}
	if ok, err := s.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Continuation: cursor}, now); err != nil || !ok {
		t.Fatal(err)
	}
	claim = claimCatalog(t, s, ctx, key, "first", now)
	if ok, err := s.FailComponentCatalog(ctx, claim, tools.CatalogFailure{Code: "upstream_denied", HTTPStatus: 403, Page: 2, Message: "Saved versions remain available."}, now); err != nil || !ok {
		t.Fatal(err)
	}
	stored := readCatalog(t, s, ctx, key)
	original := stored.Refresh
	if len(stored.Releases) != 1 || stored.Revision != 1 || original.Phase != tools.CatalogFailed || original.Continuation.Page != 1 {
		t.Fatalf("page 1 lost after page-2 403: %+v", stored)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close(context.Background()) })
	for range 20 {
		c := requestCatalog(t, restarted, ctx, key, tools.CatalogRequest{Action: "ensure"}, now.Add(time.Second))
		nextAttemptMatches := c.Refresh.NextAttemptAt == nil && original.NextAttemptAt == nil || c.Refresh.NextAttemptAt != nil && original.NextAttemptAt != nil && c.Refresh.NextAttemptAt.Equal(*original.NextAttemptAt)
		if c.Refresh.Generation != original.Generation || c.Refresh.Failures != original.Failures || !c.Refresh.Deadline.Equal(original.Deadline) || !nextAttemptMatches {
			t.Fatalf("ensure/restart reset budget: %+v", c.Refresh)
		}
	}
	if original.NextAttemptAt != nil {
		t.Fatal("permanent provider failure retained an automatic retry deadline")
	}
	if original.RetryAvailableAt == nil || !original.RetryAvailableAt.After(now) {
		t.Fatal("permanent failure lost the explicit Retry cooldown")
	}
	for _, generation := range []int64{original.Generation - 1, original.Generation} {
		early := requestCatalog(t, restarted, ctx, key, tools.CatalogRequest{Action: "retry", ExpectedGeneration: generation}, original.RetryAvailableAt.Add(-time.Millisecond))
		if early.Refresh.Generation != original.Generation {
			t.Fatal("early or stale Retry admitted")
		}
	}
	retryNow := *original.RetryAvailableAt
	retry := requestCatalog(t, restarted, ctx, key, tools.CatalogRequest{Action: "retry", ExpectedGeneration: original.Generation}, retryNow)
	if retry.Refresh.Generation != original.Generation+1 || retry.Refresh.Continuation.Page != 1 || len(retry.Releases) != 1 {
		t.Fatalf("retry lost snapshot/cursor: %+v", retry)
	}
	for attempt := int64(1); attempt <= 3; attempt++ {
		claim := claimCatalog(t, restarted, ctx, key, "restarted", retryNow)
		failure := tools.CatalogFailure{Code: "upstream_rate_limited", HTTPStatus: 429, Retryable: true, RetryAfter: time.Minute, Message: "Try again later."}
		if ok, err := restarted.FailComponentCatalog(ctx, claim, failure, retryNow); err != nil || !ok {
			t.Fatal(err)
		}
		state := readCatalog(t, restarted, ctx, key)
		if state.Refresh.Failures != attempt || len(state.Releases) != 1 {
			t.Fatalf("budget/snapshot=%+v", state)
		}
		if state.Refresh.Phase != tools.CatalogRetryWait {
			t.Fatalf("transient provider outage became terminal: %s", state.Refresh.Phase)
		}
		if _, ok, err := restarted.ClaimComponentCatalog(ctx, "early", key.Source, retryNow, time.Minute); err != nil || ok {
			t.Fatalf("early retry=%v,%v", ok, err)
		}
		retryNow = state.Refresh.NextAttemptAt.Add(time.Millisecond)
	}
	pythonKey := tools.ServiceConfig{Platform: "linux/amd64"}.ComponentKey("tools", "python")
	pythonInitial := requestCatalog(t, restarted, ctx, pythonKey, tools.CatalogRequest{Action: "ensure"}, retryNow)
	pythonOwner := claimCatalog(t, restarted, ctx, pythonKey, "python-worker", retryNow)
	pythonFailure := tools.CatalogFailure{Provider: pythonKey.Source, Code: "executor_dependency_missing", Stage: "versions", Retryable: false, Message: "Python versions are unavailable because the catalog worker is missing a required dependency."}
	if ok, err := restarted.FailComponentCatalog(ctx, pythonOwner, pythonFailure, retryNow); err != nil || !ok {
		t.Fatalf("publish Python executor failure=%v,%v", ok, err)
	}
	pythonFailed := readCatalog(t, restarted, ctx, pythonKey)
	if pythonFailed.Refresh.Phase != tools.CatalogFailed || pythonFailed.Refresh.Generation != pythonInitial.Refresh.Generation || pythonFailed.Refresh.Failure == nil || pythonFailed.Refresh.Failure.Code != "executor_dependency_missing" || pythonFailed.Refresh.Failure.Retryable || pythonFailed.Refresh.NextAttemptAt != nil || len(pythonFailed.Releases) != 0 {
		t.Fatalf("Python local failure was not a terminal empty catalog: %+v", pythonFailed)
	}
	if err := restarted.Close(ctx); err != nil {
		t.Fatal(err)
	}
	restarted, err = Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		observed := requestCatalog(t, restarted, ctx, pythonKey, tools.CatalogRequest{Action: "ensure"}, retryNow.Add(time.Second))
		if observed.Refresh.Phase != tools.CatalogFailed || observed.Refresh.Generation != pythonFailed.Refresh.Generation || observed.Refresh.Failure == nil || observed.Refresh.Failure.Code != "executor_dependency_missing" || len(observed.Releases) != 0 {
			t.Fatalf("Python GET/ensure after restart changed failure: %+v", observed)
		}
	}
	if pythonFailed.Refresh.RetryAvailableAt == nil {
		t.Fatal("Python failure lost Retry cooldown")
	}
	pythonRetryAt := *pythonFailed.Refresh.RetryAvailableAt
	pythonRetry := requestCatalog(t, restarted, ctx, pythonKey, tools.CatalogRequest{Action: "retry", ExpectedGeneration: pythonFailed.Refresh.Generation}, pythonRetryAt)
	if pythonRetry.Key.StorageID() != pythonKey.StorageID() || pythonRetry.Refresh.Generation != pythonFailed.Refresh.Generation+1 || pythonRetry.Refresh.Phase != tools.CatalogQueued {
		t.Fatalf("Python explicit Retry did not recover the same identity: %+v", pythonRetry)
	}
	pythonRecoveryOwner := claimCatalog(t, restarted, ctx, pythonKey, "fixed-python-worker", pythonRetryAt)
	pythonRelease := tools.ComponentRelease{Version: "3.13.0", Backend: "core:python", SourceIdentity: "python:3.13.0"}
	pythonSnapshot := tools.CatalogChunk{Releases: []tools.ComponentRelease{pythonRelease}, Continuation: tools.CatalogContinuation{Releases: []tools.ComponentRelease{pythonRelease}}, Latest: &tools.ComponentLatest{Release: pythonRelease, ObservedAt: pythonRetryAt, ValidUntil: pythonRetryAt.Add(time.Hour)}, Complete: true}
	if ok, err := restarted.PublishComponentCatalogChunk(ctx, pythonRecoveryOwner, pythonSnapshot, pythonRetryAt); err != nil || !ok {
		t.Fatalf("Python recovery publication=%v,%v", ok, err)
	}
	if ok, err := restarted.PublishComponentCatalogChunk(ctx, pythonOwner, tools.CatalogChunk{Complete: true}, pythonRetryAt.Add(time.Second)); err != nil || ok {
		t.Fatalf("stale Python failure owner overwrote recovery=%v,%v", ok, err)
	}
	pythonRecovered := readCatalog(t, restarted, ctx, pythonKey)
	if pythonRecovered.Refresh.Phase != tools.CatalogIdle || pythonRecovered.Refresh.Generation != pythonRetry.Refresh.Generation || pythonRecovered.Refresh.Failure != nil || pythonRecovered.Revision != 1 || len(pythonRecovered.Releases) != 1 || pythonRecovered.Latest == nil || pythonRecovered.Latest.Release.Version != "3.13.0" {
		t.Fatalf("Python explicit Retry did not publish the exact recovered snapshot: %+v", pythonRecovered)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := restarted.ReadComponentCatalog(canceled, key); err == nil || errors.Is(err, tools.ErrComponentCatalogAbsent) {
		t.Fatalf("storage error became absence: %v", err)
	}
	t.Log("component-catalog-failure-budget: PASS; HTTP 403 retained page 1; restart/20 ensures retained deadline; Retry respected cooldown; 429 stopped after 3 attempts")
}
func TestComponentCatalogResolutionFreshnessAndIdentity(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	config := tools.ServiceConfig{Platform: "linux/amd64"}
	key := config.ComponentKey("tools", "glab")
	canonical := config.ComponentKey("tools", "gitlab-cli")
	if key != canonical {
		t.Fatal("GitLab alias differs")
	}
	requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, now)
	claim := claimCatalog(t, s, ctx, key, "worker", now)
	release := tools.ComponentRelease{Version: "1.116.0", Backend: "aqua:glab"}
	until := now.Add(time.Hour)
	if ok, err := s.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Latest: &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: until}, Continuation: tools.CatalogContinuation{Releases: []tools.ComponentRelease{release}}, Complete: true}, now); err != nil || !ok {
		t.Fatal(err)
	}
	fresh := requestCatalog(t, s, ctx, canonical, tools.CatalogRequest{Action: "ensure"}, now.Add(59*time.Minute))
	if fresh.Refresh.Generation != 1 || !fresh.Latest.ValidUntil.Equal(until) {
		t.Fatal("ensure renewed observation")
	}
	if _, err := s.ReadComponentCatalog(ctx, tools.ServiceConfig{Platform: "linux/arm64"}.ComponentKey("tools", "gitlab-cli")); !errors.Is(err, tools.ErrComponentCatalogAbsent) {
		t.Fatalf("platform identity reused: %v", err)
	}
	keys, err := s.ListPublishedComponentCatalogKeys(ctx, key.Platform, now)
	if err != nil || len(keys) != 1 || keys[0] != canonical {
		t.Fatalf("published catalog keys = %v, %v", keys, err)
	}
	startup := now.Add(59 * time.Minute)
	request := tools.CatalogRequest{Action: "ensure", RefreshBefore: startup}
	queued := requestCatalog(t, s, ctx, canonical, request, startup)
	if queued.Refresh.Generation != 2 || queued.Refresh.Phase != tools.CatalogQueued || !queued.Fresh(startup) || queued.Revision != fresh.Revision {
		t.Fatalf("startup refresh did not queue while preserving the published catalog: %+v", queued)
	}
	claim = claimCatalog(t, s, ctx, key, "worker", startup)
	joined := requestCatalog(t, s, ctx, canonical, request, startup)
	if joined.Refresh.Generation != claim.Refresh.Generation || joined.Refresh.Fence != claim.Refresh.Fence || joined.Refresh.Phase != tools.CatalogRunning {
		t.Fatalf("startup refresh replaced active work: %+v", joined.Refresh)
	}
	latest := &tools.ComponentLatest{Release: release, ObservedAt: startup, ValidUntil: startup.Add(time.Hour)}
	if ok, err := s.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Latest: latest, Continuation: tools.CatalogContinuation{Releases: []tools.ComponentRelease{release}}, Complete: true}, startup); err != nil || !ok {
		t.Fatalf("publish startup refresh = %t, %v", ok, err)
	}
	refreshed := requestCatalog(t, s, ctx, canonical, request, startup)
	if refreshed.Refresh.Generation != claim.Refresh.Generation || refreshed.Refresh.Phase != tools.CatalogIdle || !refreshed.Latest.ObservedAt.Equal(startup) {
		t.Fatalf("startup retry renewed the new observation: %+v", refreshed)
	}
	expired := latest.ValidUntil
	keys, err = s.ListPublishedComponentCatalogKeys(ctx, key.Platform, expired)
	if err != nil || len(keys) != 0 {
		t.Fatalf("expired published catalog keys = %v, %v", keys, err)
	}
	request.RefreshBefore = expired
	stale := requestCatalog(t, s, ctx, canonical, request, expired)
	if stale.Refresh.Generation != claim.Refresh.Generation || stale.Refresh.Phase != tools.CatalogIdle {
		t.Fatalf("startup queued an expired observation: %+v", stale.Refresh)
	}
	t.Log("component-catalog-freshness: PASS; ordinary ensure retained the observation; startup requeued it once while keeping it available")
}

func TestComponentCatalogStatesReadTheStoredPhase(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	key := tools.ComponentCatalogKey{Kind: "tools", ID: "go", Source: "mise-v1", Platform: "linux/amd64"}
	missing := key
	missing.ID = "never-requested"
	now := time.Now()
	stored := requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure"}, now)
	check := func(phase string, attempts int64) {
		t.Helper()
		states, err := s.ComponentCatalogStates(ctx, []tools.ComponentCatalogKey{key, missing})
		if err != nil || len(states) != 1 || states[key] != (tools.ComponentCatalogState{Revision: stored.Revision, Phase: phase, Attempts: attempts}) {
			t.Fatalf("states = %+v, %v", states, err)
		}
	}
	check(tools.CatalogQueued, 0)
	claimCatalog(t, s, ctx, key, "worker", now)
	check(tools.CatalogRunning, 1)
}
