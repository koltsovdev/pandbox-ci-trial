package tools

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type testVersionSnapshot struct {
	Backend, Latest string
	Versions        []MiseVersion
	Revision        int64
	CheckedAt       time.Time
}
type demandCatalogFixture struct {
	workerRepositoryStub
	Repository
	mu                sync.Mutex
	registry          MiseRegistryState
	versions          map[string]testVersionSnapshot
	catalogs          map[string]ComponentCatalog
	requests          int
	publishedKeys     []ComponentCatalogKey
	listedPlatforms   []string
	catalogRequests   map[ComponentCatalogKey][]CatalogRequest
	failingRequestKey ComponentCatalogKey
	failFirstPublish  bool
	registryPublishes int
}

func testComponentCatalog(backend, latest string, versions []MiseVersion, now time.Time) ComponentCatalog {
	releases := make([]ComponentRelease, 0, len(versions))
	for _, v := range versions {
		releases = append(releases, ComponentRelease{Version: v.Version, Backend: backend, SourceIdentity: backend + "@" + v.Version})
	}
	return ComponentCatalog{Revision: 1, Complete: true, Releases: releases, Latest: &ComponentLatest{Release: ComponentRelease{Version: latest, Backend: backend, SourceIdentity: backend + "@" + latest}, ObservedAt: now, ValidUntil: now.Add(time.Hour)}, Refresh: CatalogRefresh{Phase: CatalogIdle}}
}
func (r *demandCatalogFixture) MiseRegistry(context.Context) (MiseRegistryState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registry, nil
}
func (r *demandCatalogFixture) PublishMiseRegistry(_ context.Context, entries []MiseRegistryEntry, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registryPublishes++
	if r.failFirstPublish && r.registryPublishes == 1 {
		return errors.New("registry publish failed")
	}
	r.registry = MiseRegistryState{Entries: entries, CheckedAt: now}
	return nil
}
func (r *demandCatalogFixture) ListPublishedComponentCatalogKeys(_ context.Context, platform string, _ time.Time) ([]ComponentCatalogKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listedPlatforms = append(r.listedPlatforms, platform)
	return r.publishedKeys, nil
}
func (r *demandCatalogFixture) ReadComponentCatalog(_ context.Context, key ComponentCatalogKey) (ComponentCatalog, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.catalogs[key.StorageID()]; ok {
		return c, nil
	}
	if v, ok := r.versions[key.ID]; ok {
		c := testComponentCatalog(v.Backend, v.Latest, v.Versions, time.Now())
		c.Key = key
		return c, nil
	}
	return ComponentCatalog{}, ErrComponentCatalogAbsent
}
func (r *demandCatalogFixture) RequestComponentCatalog(_ context.Context, key ComponentCatalogKey, request CatalogRequest, now time.Time) (ComponentCatalog, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests++
	if r.catalogRequests != nil {
		r.catalogRequests[key] = append(r.catalogRequests[key], request)
	}
	if key == r.failingRequestKey {
		return ComponentCatalog{}, errors.New("catalog request failed")
	}
	if r.catalogs == nil {
		r.catalogs = map[string]ComponentCatalog{}
	}
	if c, ok := r.catalogs[key.StorageID()]; ok {
		return c, nil
	}
	c := ComponentCatalog{ID: key.StorageID(), Key: key, Refresh: CatalogRefresh{Phase: CatalogQueued, Generation: 1, StartedAt: now, Deadline: now.Add(10 * time.Minute)}}
	r.catalogs[c.ID] = c
	return c, nil
}
func (r *demandCatalogFixture) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	return nil, nil
}

func TestPreparationSupervisorRefreshesPublishedCatalogsOnceOnStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		config := ServiceConfig{Platform: "linux/amd64"}
		codex := config.ComponentKey("tools", "codex")
		failing := config.ComponentKey("tools", "python")
		healthy := config.ComponentKey("services", "mongo")
		otherSource := config.ComponentKey("tools", "go")
		otherSource.Source = "old-mise"
		otherPlatform := config.ComponentKey("tools", "ruby")
		otherPlatform.Platform = "linux/arm64"
		repo := &demandCatalogFixture{
			publishedKeys:     []ComponentCatalogKey{codex, otherSource, failing, otherPlatform, healthy},
			catalogRequests:   make(map[ComponentCatalogKey][]CatalogRequest),
			failingRequestKey: failing,
			failFirstPublish:  true,
		}
		w := &Worker{repository: repo, now: time.Now, config: WorkerConfig{
			Service: config, Mise: fixedMiseInput{}, PollEvery: time.Second, RefreshEvery: time.Minute,
		}}
		startup := time.Now().UTC().Truncate(time.Millisecond)
		inspect := func(check func()) {
			synctest.Wait()
			repo.mu.Lock()
			defer repo.mu.Unlock()
			check()
		}
		go w.runPreparationSupervisor(ctx)
		inspect(func() {
			if repo.registryPublishes != 1 || len(repo.listedPlatforms) != 0 || repo.requests != 0 {
				t.Fatalf("failed registry publish ran discovery: publishes=%d, lists=%v, requests=%d", repo.registryPublishes, repo.listedPlatforms, repo.requests)
			}
		})

		time.Sleep(10 * time.Second)
		inspect(func() {
			if len(repo.listedPlatforms) != 1 || repo.listedPlatforms[0] != config.Platform {
				t.Fatalf("catalog list platforms = %v", repo.listedPlatforms)
			}
			for _, key := range []ComponentCatalogKey{codex, failing, healthy} {
				got := repo.catalogRequests[key]
				if len(got) != 1 || got[0].Action != "ensure" || !got[0].RefreshBefore.Equal(startup) {
					t.Fatalf("startup requests for %s = %+v, want cutoff %s", key.ID, got, startup)
				}
			}
			if len(repo.catalogRequests[otherSource]) != 0 || len(repo.catalogRequests[otherPlatform]) != 0 {
				t.Fatalf("unexpected requests outside the configured source and platform: %+v", repo.catalogRequests)
			}
		})

		time.Sleep(10 * time.Second)
		inspect(func() {
			if repo.registryPublishes != 2 || len(repo.catalogRequests[failing]) != 1 {
				t.Fatal("a single catalog error retried the registry pass")
			}
		})

		time.Sleep(50 * time.Second)
		inspect(func() {
			got := repo.catalogRequests[codex]
			if repo.registryPublishes != 3 || len(repo.listedPlatforms) != 1 || len(got) != 2 || !got[1].RefreshBefore.IsZero() {
				t.Fatalf("scheduled refresh retained startup state: publishes=%d, lists=%v, requests=%+v", repo.registryPublishes, repo.listedPlatforms, got)
			}
		})
	})
}

func TestComponentCatalogReadsNeverRequestDiscoveryAndPreserveFailureData(t *testing.T) {
	now := time.Now().UTC()
	key := ServiceConfig{}.ComponentKey("services", "mongo")
	snapshot := testComponentCatalog("docker", "8.0.4", []MiseVersion{{Version: "8.0.4"}}, now.Add(-2*time.Hour))
	retryAt := now.Add(time.Minute)
	snapshot.Refresh = CatalogRefresh{Phase: CatalogFailed, Generation: 7, Attempts: 3, NextAttemptAt: &retryAt, Failure: &CatalogFailure{Code: "upstream_denied", Message: "Saved versions remain available."}}
	repo := &demandCatalogFixture{catalogs: map[string]ComponentCatalog{key.StorageID(): snapshot}}
	service := &Service{repository: repo, now: func() time.Time { return now }}
	for range 20 {
		result, err := service.SearchComponentVersions(context.Background(), "services", "mongo", "", 1, 20)
		if err != nil || len(result.Versions) != 1 || result.Fresh || result.Refresh.Generation != 7 || result.Refresh.Phase != CatalogFailed || result.RetryAfterMS != 60000 {
			t.Fatalf("saved state=%+v,error=%v", result, err)
		}
	}
	snapshot.Refresh.NextAttemptAt = nil
	snapshot.Refresh.RetryAvailableAt = &retryAt
	repo.catalogs[key.StorageID()] = snapshot
	permanent, err := service.SearchComponentVersions(context.Background(), "services", "mongo", "", 1, 20)
	if err != nil || permanent.RetryAfterMS != 60000 {
		t.Fatalf("permanent cooldown projection: %+v %v", permanent, err)
	}
	if repo.requests != 0 {
		t.Fatalf("GET enqueued %d refreshes", repo.requests)
	}
	if _, err := service.SearchComponentVersions(context.Background(), "services", "mongo", "", 2, 20, snapshot.Revision+1); !errors.Is(err, ErrCatalogRevisionConflict) {
		t.Fatalf("pagination conflict=%v", err)
	}
	absent, err := service.SearchComponentVersions(context.Background(), "browser", "playwright-chromium", "", 1, 20)
	if err != nil || absent.LatestVersion != nil || absent.Total != nil || len(absent.Versions) != 0 || repo.requests != 0 {
		t.Fatalf("absent=%+v,error=%v", absent, err)
	}
}

func TestCatalogFailureKeepsLocalUpstreamAndContractOutcomesDistinct(t *testing.T) {
	now := time.Now().UTC()
	key := ServiceConfig{Platform: "linux/amd64"}.ComponentKey("tools", "python")
	tests := []struct {
		name      string
		err       error
		code      string
		retryable bool
		stage     string
		status    int
	}{
		{"missing dependency", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureDependency, Dependency: "bash"}, "executor_dependency_missing", false, "versions", 0},
		{"denied executable", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureLaunch, Dependency: "mise"}, "executor_unavailable", false, "versions", 0},
		{"invalid provider response", &MiseCommandError{Stage: "latest", Backend: "core:python", Kind: miseFailureResponse}, "provider_response_invalid", false, "latest", 0},
		{"timeout", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureTimeout, TimedOut: true}, "upstream_timeout", true, "versions", 0},
		{"transient status", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureUpstream, HTTPStatus: 503, Transient: true}, "upstream_unavailable", true, "versions", 503},
		{"rejected status", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureUpstream, HTTPStatus: 403}, "upstream_rejected", false, "versions", 403},
		{"unknown command exit", &MiseCommandError{Stage: "versions", Backend: "core:python", Kind: miseFailureCommand}, "mise_command_failed", true, "versions", 0},
		{"caller cancellation", context.Canceled, "canceled", false, "discovery", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failure := catalogFailure(tc.err, key, now)
			if failure.Code != tc.code || failure.Retryable != tc.retryable || failure.Stage != tc.stage || failure.HTTPStatus != tc.status || failure.Message == "" {
				t.Fatalf("failure=%+v want code=%s retryable=%t stage=%s status=%d", failure, tc.code, tc.retryable, tc.stage, tc.status)
			}
			if strings.Contains(failure.Message, "Saved versions remain available") {
				t.Fatalf("failure assumed cache contents: %q", failure.Message)
			}
		})
	}
}

func TestCatalogFailureMessagesUseTheAuthoritativeSavedReleaseCount(t *testing.T) {
	now := time.Now().UTC()
	failure := &CatalogFailure{Code: "upstream_unavailable", Message: "Versions could not be refreshed. Saved versions remain available."}
	empty := componentVersionResult(ComponentCatalog{Refresh: CatalogRefresh{Phase: CatalogFailed, Failure: failure}}, "", 1, 20, now)
	if empty.SavedReleaseCount != 0 || empty.Refresh.Failure == nil || !strings.Contains(empty.Refresh.Failure.Message, "No saved versions are available.") || strings.Contains(empty.Refresh.Failure.Message, "Saved versions remain available.") {
		t.Fatalf("empty failure retained a stale saved-version claim: %+v", empty)
	}

	populated := componentVersionResult(ComponentCatalog{Releases: []ComponentRelease{{Version: "3.13.0"}}, Refresh: CatalogRefresh{Phase: CatalogFailed, Failure: failure}}, "", 1, 20, now)
	if populated.SavedReleaseCount != 1 || populated.Refresh.Failure == nil || !strings.Contains(populated.Refresh.Failure.Message, "Previously saved versions remain available.") || strings.Contains(populated.Refresh.Failure.Message, "Saved versions remain available.") {
		t.Fatalf("populated failure did not use the saved snapshot count: %+v", populated)
	}
}

func TestComponentCatalogKeyAndObservationAuthority(t *testing.T) {
	config := ServiceConfig{Platform: "linux/amd64"}
	if config.ComponentKey("tools", "glab") != config.ComponentKey("tools", "gitlab-cli") {
		t.Fatal("GitLab canonical identity diverged")
	}
	keys := []ComponentCatalogKey{config.ComponentKey("tools", "postgres"), config.ComponentKey("services", "postgres"), ServiceConfig{Platform: "linux/arm64"}.ComponentKey("services", "postgres"), ServiceConfig{CatalogSources: map[string]string{"services": "fixture-v2"}}.ComponentKey("services", "postgres")}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k.StorageID()] {
			t.Fatal("catalog identities collided")
		}
		seen[k.StorageID()] = true
	}
	now := time.Now()
	c := testComponentCatalog("core:go", "1.19.13", []MiseVersion{{Version: "1.19.13"}}, now)
	release, until, err := ResolveComponentSelector(c, environment.Selector{Kind: environment.SelectLatest}, now.Add(59*time.Minute))
	if err != nil || release.Version != "1.19.13" || !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("authority renewed=%v,%v", until, err)
	}
	if _, _, err := ResolveComponentSelector(c, environment.Selector{Kind: environment.SelectLatest}, now.Add(time.Hour)); !errors.Is(err, ErrCatalogPending) {
		t.Fatal("expired Latest admitted")
	}
	release, until, err = ResolveComponentSelector(c, environment.Selector{Kind: environment.SelectExact, Version: "1.19.13"}, now.Add(2*time.Hour))
	if err != nil || release.Version != "1.19.13" || !until.IsZero() {
		t.Fatal("Exact drifted or inherited mutable expiry")
	}
}

func (r *demandCatalogFixture) Artifact(context.Context, string) (Artifact, error) {
	return Artifact{}, ErrCatalogUnavailable
}
func (r *demandCatalogFixture) EnsureArtifact(_ context.Context, a Artifact, _ int) (Artifact, bool, error) {
	return a, true, nil
}
