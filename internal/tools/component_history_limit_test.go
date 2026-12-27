package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// The body Docker Hub returns for anonymous tag pages past offset 1000.
const dockerHubCeilingBody = `{"message":"pagination offset too large for anonymous requests; sign in to page further","errinfo":{}}`

type dockerHubDenial func(kind string, page int) (int, string)

type dockerHubHistory struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []string
}

// newDockerHubHistory serves a postgres history of 15 pages in Docker Hub's
// shape. The alias matches 18.1 on page 1; page k also carries 17.k.
func newDockerHubHistory(t *testing.T, deny dockerHubDenial) *dockerHubHistory {
	t.Helper()
	h := &dockerHubHistory{}
	const base = "/v2/repositories/library/postgres/tags"
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, page := "page", 0
		switch {
		case r.URL.Path == base+"/latest":
			kind = "alias"
		case strings.HasPrefix(r.URL.Path, base+"/"):
			kind = "exact:" + strings.TrimPrefix(r.URL.Path, base+"/")
		default:
			page, _ = strconv.Atoi(r.URL.Query().Get("page"))
		}
		h.mu.Lock()
		if kind == "page" {
			h.requests = append(h.requests, fmt.Sprintf("page:%d", page))
		} else {
			h.requests = append(h.requests, kind)
		}
		h.mu.Unlock()
		if status, body := deny(strings.SplitN(kind, ":", 2)[0], page); status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		switch {
		case kind == "alias":
			_ = json.NewEncoder(w).Encode(fixtureServiceTag("latest", "a"))
		case kind == "exact:18.1":
			_ = json.NewEncoder(w).Encode(fixtureServiceTag("18.1", "a"))
		case strings.HasPrefix(kind, "exact:17."):
			n, _ := strconv.Atoi(strings.TrimPrefix(kind, "exact:17."))
			_ = json.NewEncoder(w).Encode(fixtureServiceTag(fmt.Sprintf("17.%d", n), strconv.Itoa(n%10)))
		default:
			results := []any{fixtureServiceTag(fmt.Sprintf("17.%d", page), strconv.Itoa(page%10))}
			if page == 1 {
				results = append(results, fixtureServiceTag("18.1", "a"))
			}
			next := ""
			if page < 15 {
				next = fmt.Sprintf("%s%s?ordering=last_updated&page=%d&page_size=100", h.server.URL, base, page+1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "next": next})
		}
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *dockerHubHistory) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	requests := h.requests
	h.requests = nil
	return requests
}

func (h *dockerHubHistory) adapter() ServiceImageResolver {
	return ServiceImageResolver{Endpoint: h.server.URL, Client: h.server.Client()}
}

func postgresCatalogKey() ComponentCatalogKey {
	return ServiceConfig{Platform: "linux/amd64"}.ComponentKey("services", "postgres")
}

// discoverUntilStop runs chunks as the worker would, carrying the published
// continuation, until a chunk completes or fails.
func discoverUntilStop(t *testing.T, adapter ServiceImageResolver, c ComponentCatalog, now time.Time) (CatalogChunk, int, error) {
	t.Helper()
	for chunks := 1; chunks <= 20; chunks++ {
		chunk, err := adapter.DiscoverComponentChunk(context.Background(), c, now)
		if err != nil || chunk.Complete {
			return chunk, chunks, err
		}
		c.Refresh.Continuation = chunk.Continuation
	}
	t.Fatal("discovery did not stop")
	return CatalogChunk{}, 0, nil
}

func historyPages(requests []string) int {
	pages := 0
	for _, request := range requests {
		if strings.HasPrefix(request, "page:") {
			pages++
		}
	}
	return pages
}

func TestDockerHubPaginationCeilingEndsTheHistoryScan(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		deniedAt int
	}{
		{"recorded body at offset 1000", http.StatusForbidden, dockerHubCeilingBody, 11},
		{"other body at offset 1000", http.StatusUnauthorized, "denied", 11},
		{"recorded body before offset 1000", http.StatusForbidden, dockerHubCeilingBody, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newDockerHubHistory(t, func(kind string, page int) (int, string) {
				if kind == "page" && page >= tc.deniedAt {
					return tc.status, tc.body
				}
				return 0, ""
			})
			now := time.Now().UTC()
			chunk, chunks, err := discoverUntilStop(t, hub.adapter(), ComponentCatalog{Key: postgresCatalogKey()}, now)
			fetched := tc.deniedAt - 1
			if err != nil || !chunk.Complete || !chunk.Continuation.ScanComplete || !chunk.Continuation.HistoryLimited || chunks != tc.deniedAt {
				t.Fatalf("chunks=%d chunk=%+v err=%v", chunks, chunk, err)
			}
			if chunk.Latest == nil || chunk.Latest.Release.Version != "18.1" || !chunk.Latest.ValidUntil.Equal(now.Add(CatalogObservationTTL)) {
				t.Fatalf("latest=%+v", chunk.Latest)
			}
			if chunk.Continuation.Page != fetched || len(chunk.Continuation.Releases) != fetched+1 || len(chunk.Releases) != 0 {
				t.Fatalf("history=%d pages %d releases, last chunk %d", chunk.Continuation.Page, len(chunk.Continuation.Releases), len(chunk.Releases))
			}
			if pages := historyPages(hub.take()); pages != tc.deniedAt {
				t.Fatalf("history requests=%d", pages)
			}
		})
	}
}

func TestDockerHubDenialOutsideTheCeilingStaysDenied(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		kind     string
		page     int
		exact    string
		wantPage int
		fetched  int
	}{
		{"other body before offset 1000", http.StatusForbidden, "provider denied secret details", "page", 4, "", 4, 3},
		{"server error at offset 1000", http.StatusServiceUnavailable, dockerHubCeilingBody, "page", 11, "", 11, 10},
		{"recorded body on the first page", http.StatusForbidden, dockerHubCeilingBody, "page", 1, "", 1, 0},
		{"recorded body on the alias", http.StatusForbidden, dockerHubCeilingBody, "alias", 0, "", 0, 0},
		{"recorded body on the verified tag", http.StatusForbidden, dockerHubCeilingBody, "exact", 0, "", 1, 1},
		{"recorded body on an exact pin", http.StatusForbidden, dockerHubCeilingBody, "exact", 0, "17.3", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newDockerHubHistory(t, func(kind string, page int) (int, string) {
				if kind == tc.kind && page >= tc.page {
					return tc.status, tc.body
				}
				return 0, ""
			})
			c := ComponentCatalog{Key: postgresCatalogKey()}
			c.Refresh.Continuation.Exact = tc.exact
			chunk, _, err := discoverUntilStop(t, hub.adapter(), c, time.Now())
			var denied *ProviderError
			if !errors.As(err, &denied) || denied.Failure.HTTPStatus != tc.status || denied.Failure.Page != tc.wantPage {
				t.Fatalf("chunk=%+v err=%v", chunk, err)
			}
			failure := catalogFailure(err, c.Key, time.Now())
			wantCode, wantRetry := "upstream_denied", false
			if tc.status >= 500 {
				wantCode, wantRetry = "upstream_unavailable", true
			}
			if failure.Code != wantCode || failure.Retryable != wantRetry || chunk.Complete || chunk.Continuation.HistoryLimited || chunk.Continuation.Page != tc.fetched {
				t.Fatalf("failure=%+v continuation=%+v", failure, chunk.Continuation)
			}
			// A later history page that fails still publishes the verified alias.
			if wantLatest := tc.kind == "page" && tc.page > 1; (chunk.Latest != nil) != wantLatest {
				t.Fatalf("latest=%+v", chunk.Latest)
			}
			for _, text := range []string{err.Error(), failure.Message} {
				if strings.Contains(text, "sign in") || strings.Contains(text, "secret") {
					t.Fatalf("provider body leaked: %q", text)
				}
			}
		})
	}
}

// The persisted shape older workers left behind: ten verified history pages,
// then a permanent upstream_denied at page 11 and an expired Latest.
func TestStuckHistoryCeilingDenialResumesToACompleteCatalog(t *testing.T) {
	hub := newDockerHubHistory(t, func(kind string, page int) (int, string) {
		if kind == "page" && page >= 11 {
			return http.StatusForbidden, dockerHubCeilingBody
		}
		return 0, ""
	})
	key := postgresCatalogKey()
	failedAt := time.Date(2026, 12, 10, 6, 30, 0, 0, time.UTC)
	c := ComponentCatalog{Key: key}
	for range 10 {
		chunk, err := hub.adapter().DiscoverComponentChunk(context.Background(), c, failedAt.Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		c.Refresh.Continuation = chunk.Continuation
		if chunk.Latest != nil {
			c.Latest = chunk.Latest
		}
	}
	hub.take()
	retryAt := failedAt.Add(2 * time.Second)
	c.Refresh = CatalogRefresh{Phase: CatalogFailed, Generation: 4, Attempts: 1, Failures: 1, RetryAvailableAt: &retryAt, Continuation: c.Refresh.Continuation,
		Failure: &CatalogFailure{Provider: "docker-hub-v1", Code: "upstream_denied", Stage: "discovery", Page: 11, HTTPStatus: 403, Message: "The version provider rejected the refresh. Saved versions remain available.", OccurredAt: failedAt}}
	if c.Refresh.Continuation.Page != 10 || !strings.Contains(c.Refresh.Continuation.Next, "page=11") {
		t.Fatalf("fixture is not the persisted shape: %+v", c.Refresh.Continuation)
	}
	now := failedAt.Add(2 * time.Hour)
	latest := environment.Selector{Kind: environment.SelectLatest}
	if _, _, err := ResolveComponentSelector(c, latest, now); err == nil || errors.Is(err, ErrCatalogPending) {
		t.Fatalf("stuck catalog resolved: %v", err)
	}
	refresh := c.ForSelector(latest).Refresh
	if refresh.ScheduledRefreshDue(failedAt.Add(time.Second)) || !refresh.ScheduledRefreshDue(now) {
		t.Fatal("the stuck denial is not scheduled once its backoff passes")
	}
	// The store resumes the continuation for a due refresh; the chunk verifies
	// the alias from saved pages and ends at the ceiling.
	chunk, err := hub.adapter().DiscoverComponentChunk(context.Background(), c, now)
	if err != nil || !chunk.Complete || !chunk.Continuation.HistoryLimited || chunk.Latest == nil || chunk.Latest.Release.Version != "18.1" {
		t.Fatalf("chunk=%+v err=%v", chunk, err)
	}
	if requests := hub.take(); strings.Join(requests, ",") != "alias,exact:18.1,alias,page:11" {
		t.Fatalf("requests=%v", requests)
	}
	c.Latest, c.Complete = chunk.Latest, true
	c.Refresh = CatalogRefresh{Phase: CatalogIdle, Generation: 5, Continuation: chunk.Continuation}
	if release, _, err := ResolveComponentSelector(c, latest, now); err != nil || release.Version != "18.1" {
		t.Fatalf("healed catalog: %+v %v", release, err)
	}
}

func TestScheduledRefreshHealsOnlyTheHistoryCeilingDenial(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ceiling := CatalogFailure{Provider: "docker-hub-v1", Code: "upstream_denied", Stage: "discovery", Page: 11, HTTPStatus: 403, OccurredAt: failedAt}
	for _, tc := range []struct {
		name   string
		change func(*CatalogRefresh)
		due    bool
	}{
		{"403 at page 11", func(*CatalogRefresh) {}, true},
		{"401 past page 11", func(r *CatalogRefresh) { r.Failure.HTTPStatus, r.Failure.Page = 401, 14 }, true},
		{"before the ceiling", func(r *CatalogRefresh) { r.Failure.Page = 10 }, false},
		{"another provider", func(r *CatalogRefresh) { r.Failure.Provider = "mise-v1" }, false},
		{"another code", func(r *CatalogRefresh) { r.Failure.Code = "catalog_incomplete" }, false},
		{"another status", func(r *CatalogRefresh) { r.Failure.HTTPStatus = 404 }, false},
		{"another stage", func(r *CatalogRefresh) { r.Failure.Stage = "verification" }, false},
		{"not failed", func(r *CatalogRefresh) { r.Phase = CatalogIdle }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := ceiling
			r := CatalogRefresh{Phase: CatalogFailed, Failures: 1, Failure: &failure}
			tc.change(&r)
			if got := r.ScheduledRefreshDue(time.Now()); got != tc.due {
				t.Fatalf("due=%t", got)
			}
		})
	}
	// A repeat cannot spin: consecutive failures keep the hourly backoff.
	failure := ceiling
	r := CatalogRefresh{Phase: CatalogFailed, Failures: 8, Failure: &failure}
	if r.ScheduledRefreshDue(failedAt.Add(59*time.Minute)) || !r.ScheduledRefreshDue(failedAt.Add(time.Hour)) {
		t.Fatal("repeated ceiling denials skipped the backoff")
	}
}

// The store carries the published Latest into later claims of the same
// generation; those chunks fetch only the alias and their page.
func TestDockerHubScanVerifiesLatestOncePerGeneration(t *testing.T) {
	hub := newDockerHubHistory(t, func(kind string, page int) (int, string) {
		if kind == "page" && page >= 11 {
			return http.StatusForbidden, dockerHubCeilingBody
		}
		return 0, ""
	})
	started := time.Now().UTC()
	earlier := &ComponentLatest{Release: ComponentRelease{Version: "18.1"}, ObservedAt: started.Add(-time.Minute), ValidUntil: started.Add(59 * time.Minute)}
	c := ComponentCatalog{Key: postgresCatalogKey(), Latest: earlier, Refresh: CatalogRefresh{StartedAt: started}}
	var chunk CatalogChunk
	for chunks := 1; !chunk.Complete; chunks++ {
		var err error
		chunk, err = hub.adapter().DiscoverComponentChunk(context.Background(), c, started.Add(time.Duration(chunks)*time.Second))
		if err != nil || chunks > 11 {
			t.Fatalf("chunk %d: %+v %v", chunks, chunk, err)
		}
		c.Refresh.Continuation = chunk.Continuation
		if chunk.Latest != nil {
			c.Latest = chunk.Latest
		}
	}
	if chunk.Latest == nil || chunk.Latest.Release.Version != "18.1" || chunk.Latest.ObservedAt.Before(started) || !chunk.Continuation.HistoryLimited {
		t.Fatalf("final chunk=%+v", chunk)
	}
	counts := map[string]int{}
	requests := hub.take()
	for _, request := range requests {
		counts[strings.SplitN(request, ":", 2)[0]]++
	}
	if len(requests) != 24 || counts["page"] != 11 || counts["exact"] != 1 || counts["alias"] != 12 {
		t.Fatalf("requests=%d %v", len(requests), counts)
	}
}

// A history cut at the ceiling is not reported as the whole history: no
// complete flag and no total, so the picker keeps its incomplete notice.
func TestHistoryLimitedCatalogIsNotReportedComplete(t *testing.T) {
	now := time.Now().UTC()
	c := ComponentCatalog{Key: postgresCatalogKey(), Complete: true, Releases: []ComponentRelease{{Version: "18.1"}, {Version: "12.22"}}}
	if full := componentVersionResult(c, "", 1, 20, now); !full.Complete || full.Total == nil || *full.Total != 2 {
		t.Fatalf("full history=%+v", full)
	}
	c.HistoryLimited = true
	limited := componentVersionResult(c, "", 1, 20, now)
	encoded, _ := json.Marshal(limited)
	if limited.Complete || limited.Total != nil || len(limited.Versions) != 2 || strings.Contains(string(encoded), "total_count") || !strings.Contains(string(encoded), `"complete":false`) {
		t.Fatalf("limited history=%s", encoded)
	}
}
