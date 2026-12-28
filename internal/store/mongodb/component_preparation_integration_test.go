//go:build integration

package mongodb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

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
