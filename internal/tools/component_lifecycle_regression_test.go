package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func fixtureServiceTag(version, digest string) map[string]any {
	return map[string]any{"name": version, "digest": "sha256:" + strings.Repeat(digest, 64), "images": []map[string]string{{"os": "linux", "architecture": "amd64", "digest": "sha256:" + strings.Repeat("b", 64)}}}
}
func TestComponentDiscoveryPartialFailureKeepsIndependentLatest(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest"):
			json.NewEncoder(w).Encode(fixtureServiceTag("latest", "a"))
		case strings.HasSuffix(r.URL.Path, "/8.0.4"):
			json.NewEncoder(w).Encode(fixtureServiceTag("8.0.4", "a"))
		case r.URL.Query().Get("page") == "2":
			http.Error(w, "provider denied secret details", http.StatusForbidden)
		default:
			json.NewEncoder(w).Encode(map[string]any{"results": []any{fixtureServiceTag("8", "a"), fixtureServiceTag("8.0", "a"), fixtureServiceTag("8.0.4", "a")}, "next": "?page=2"})
		}
	}))
	defer server.Close()
	now := time.Now()
	key := ServiceConfig{Platform: "linux/amd64"}.ComponentKey("services", "mongo")
	adapter := ServiceImageResolver{Endpoint: server.URL, Client: server.Client()}
	first, err := adapter.DiscoverComponentChunk(context.Background(), ComponentCatalog{Key: key}, now)
	if err != nil || first.Complete || first.Latest == nil || first.Latest.Release.Version != "8.0.4" || len(first.Releases) != 1 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := adapter.DiscoverComponentChunk(context.Background(), ComponentCatalog{Key: key, Latest: first.Latest, Releases: first.Releases, Refresh: CatalogRefresh{Continuation: first.Continuation}}, now.Add(time.Second))
	var denied *ProviderError
	if !errors.As(err, &denied) || denied.Failure.HTTPStatus != 403 || denied.Failure.Code != "upstream_denied" || denied.Failure.Retryable || second.Continuation.Page != 1 || !reflect.DeepEqual(second.Continuation.Releases, first.Releases) {
		t.Fatalf("second=%+v error=%v", second, err)
	}
	if second.Latest == nil || second.Latest.Release.Version != "8.0.4" {
		t.Fatalf("denied page withheld the verified alias: %+v", second.Latest)
	}
	if calls.Load() != 8 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
	t.Log("component-provider-partial: PASS; Latest verified before page2; HTTP403 retained cursor and exact data")
}

func TestComponentDiscoveryFinalCheckResumesWithoutPageRestart(t *testing.T) {
	var pageCalls, aliasCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest"):
			aliasCalls++
			if aliasCalls == 2 {
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			json.NewEncoder(w).Encode(fixtureServiceTag("latest", "a"))
		case strings.HasSuffix(r.URL.Path, "/8.0.4"):
			json.NewEncoder(w).Encode(fixtureServiceTag("8.0.4", "a"))
		default:
			pageCalls++
			json.NewEncoder(w).Encode(map[string]any{"results": []any{fixtureServiceTag("8.0.4", "a")}, "next": nil})
		}
	}))
	defer server.Close()
	adapter := ServiceImageResolver{Endpoint: server.URL}
	c := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("services", "mongo")}
	first, err := adapter.DiscoverComponentChunk(context.Background(), c, time.Now())
	if err == nil || !first.Continuation.ScanComplete {
		t.Fatalf("checkpoint=%+v,%v", first, err)
	}
	c.Refresh.Continuation = first.Continuation
	second, err := adapter.DiscoverComponentChunk(context.Background(), c, time.Now())
	if err != nil || !second.Complete || second.Latest == nil || pageCalls != 1 {
		t.Fatalf("resume=%+v,%v page calls=%d", second, err, pageCalls)
	}
}

func TestComponentDiscoveryRejectsOriginCyclesPlatformsAndAliasDrift(t *testing.T) {
	for _, scenario := range []string{"foreign_cursor", "cursor_cycle", "platform", "alias_drift", "record_limit"} {
		t.Run(scenario, func(t *testing.T) {
			aliasCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/latest") {
					aliasCalls++
					tag := fixtureServiceTag("latest", "a")
					if scenario == "platform" {
						tag["images"] = []any{}
					}
					if scenario == "alias_drift" && aliasCalls > 1 {
						tag = fixtureServiceTag("latest", "c")
					}
					json.NewEncoder(w).Encode(tag)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/8.0.4") {
					json.NewEncoder(w).Encode(fixtureServiceTag("8.0.4", "a"))
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"results": []any{fixtureServiceTag("8.0.4", "a")}, "next": nil})
			}))
			defer server.Close()
			c := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("services", "mongo")}
			switch scenario {
			case "foreign_cursor":
				c.Refresh.Continuation.Next = "https://different.invalid/v2/repositories/library/mongo/tags"
			case "cursor_cycle":
				c.Refresh.Continuation.Next = server.URL + "/v2/repositories/library/mongo/tags?page=2"
				c.Refresh.Continuation.Visited = []string{c.Refresh.Continuation.Next}
			case "record_limit":
				for i := range CatalogMaxRecords + 1 {
					c.Refresh.Continuation.Releases = append(c.Refresh.Continuation.Releases, ComponentRelease{Version: fmt.Sprintf("1.0.%d", i)})
				}
			}
			chunk, err := (ServiceImageResolver{Endpoint: server.URL}).DiscoverComponentChunk(context.Background(), c, time.Now())
			if err == nil || chunk.Latest != nil || chunk.Complete {
				t.Fatalf("invalid source published: %+v,%v", chunk, err)
			}
		})
	}
}

func TestUpstreamRetryGraduatesAndHonorsProviderCooldown(t *testing.T) {
	for i, want := range []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour} {
		if got := upstreamRetryDelay(int64(i+1), 0, 0); got != want {
			t.Fatalf("failure %d: %v, want %v", i+1, got, want)
		}
	}
	if UpstreamRetryDelay(1, 10*time.Minute) != 10*time.Minute {
		t.Fatal("valid provider cooldown shortened")
	}
	if got := UpstreamRetryDelay(25, 0); got != time.Hour {
		t.Fatalf("saturated upstream retry delay: %v", got)
	}
}

func TestProfileCatalogPreparationReportsLogicalAttemptsAndExpiredClaims(t *testing.T) {
	now := time.Now().UTC()
	start, progress, lease := now.Add(-time.Minute), now.Add(-time.Second), now.Add(time.Minute)
	profile := environment.Profile{ID: "profile", Revision: 1, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}}}
	worker := WorkerState{HeartbeatAt: now}
	refresh := CatalogRefresh{Phase: CatalogRunning, Generation: 1, Fence: 8, Attempts: 8, StartedAt: start, ServedAt: progress, LeaseUntil: &lease}
	project := func() *environment.Preparation {
		return ProjectProfilePreparation(profile, nil, map[string]ComponentCatalog{"tools:go": {Refresh: refresh}}, worker, now).Preparation
	}
	p := project()
	if p.State != "running" || p.Stage != "resolving_versions" || p.Attempt != 1 || p.MaxAttempts != 3 || p.ProgressRevision != 8 || p.StageStartedAt == nil || !p.StageStartedAt.Equal(start) || p.LastProgressAt == nil || !p.LastProgressAt.Equal(progress) {
		t.Fatalf("chunk count misrepresented as attempts: %+v", p)
	}
	lease = now.Add(-time.Second)
	if p := project(); p.State != "unknown" || p.ReasonCode != "catalog_lease_expired" {
		t.Fatalf("expired claim reported running: %+v", p)
	}
	retry := now.Add(time.Minute)
	refresh.Phase, refresh.Failures, refresh.NextAttemptAt = CatalogRetryWait, 2, &retry
	refresh.Failure = &CatalogFailure{Code: "upstream_unavailable", Message: "Version provider unavailable.", OccurredAt: now}
	if p := project(); p.State != "retry_wait" || p.Attempt != 2 || p.NextAttemptAt == nil || !p.NextAttemptAt.Equal(retry) || p.LastProgressAt == nil || !p.LastProgressAt.Equal(now) {
		t.Fatalf("retry facts missing: %+v", p)
	}
}

func TestProfileCatalogRetryUsesAllUnresolvedCooldownsAndIgnoresSavedExact(t *testing.T) {
	now := time.Now().UTC()
	later, earlier := now.Add(time.Minute), now.Add(-time.Minute)
	profile := environment.Profile{ID: "profile", Revision: 1, Work: &environment.PreparationWork{Phase: "idle", Fence: 9}, Definition: environment.Definition{Tools: []environment.ToolChoice{
		{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}},
		{ID: "node", Selector: environment.Selector{Kind: environment.SelectLatest}},
		{ID: "python", Selector: environment.Selector{Kind: environment.SelectExact, Version: "3.13.0"}},
	}}}
	failed := func(code string, retry *time.Time) ComponentCatalog {
		return ComponentCatalog{Refresh: CatalogRefresh{Phase: CatalogFailed, Generation: 2, Failures: 1, NextAttemptAt: retry, Failure: &CatalogFailure{Code: code, Message: code}}}
	}
	saved := failed("saved-refresh-failed", &later)
	saved.Releases = []ComponentRelease{{Version: "3.13.0", Backend: "python", SourceIdentity: "python@3.13.0"}}
	catalogs := map[string]ComponentCatalog{"tools:go": failed("go-failed", &earlier), "tools:node": failed("node-failed", &later), "tools:python": saved}
	for i := 0; i < 100; i++ {
		p := ProjectProfilePreparation(profile, nil, catalogs, WorkerState{HeartbeatAt: now}, now).Preparation
		if p.State != "failed" || p.CanRetry || p.ReasonCode != "node-failed" || p.RetryAvailableAt == nil || !p.RetryAvailableAt.Equal(later) || len(p.CatalogGenerations) != 2 || p.CatalogGenerations["tools:python"] != 0 || p.WorkFence != 0 {
			t.Fatalf("non-deterministic or inapplicable Retry: %+v", p)
		}
	}
	p := ProjectProfilePreparation(profile, nil, catalogs, WorkerState{HeartbeatAt: later}, later).Preparation
	if !p.CanRetry || p.Attempt != 1 {
		t.Fatalf("expired cooldown did not permit Retry: %+v", p)
	}
	profile.Status, profile.Failure = "failed", "Exact release was not found."
	p = ProjectProfilePreparation(profile, nil, nil, WorkerState{HeartbeatAt: now}, now).Preparation
	if p.Stage != "resolving_versions" {
		t.Fatalf("resolution failure invented input freezing: %+v", p)
	}
}
