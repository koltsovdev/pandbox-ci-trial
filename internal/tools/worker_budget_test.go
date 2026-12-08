package tools

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/koltsovdev/pandbox/internal/observability"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// GitLab sorts release metadata by publication time, while the provider's
// Latest contract selects stable releases. Newer prereleases can therefore
// precede the required stable version without invalidating the catalog.
func TestGitLabRequiredLatestSurvivesSlowOptionalChecksumHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), CatalogChunkTimeout)
		defer cancel()
		documents := []map[string]any{}
		for index, version := range []string{"3.0.0-alpha.3", "3.0.0-alpha.2", "3.0.0-alpha.1", "2.0.0"} {
			documents = append(documents, map[string]any{"tag_name": "v" + version, "released_at": time.Now().Add(-time.Duration(index+1) * time.Hour).Format(time.RFC3339), "assets": map[string]any{"links": []map[string]string{{"name": "checksums", "url": "https://gitlab.example/gitlab-org/cli/-/releases/v" + version + "/downloads/checksums.txt"}}}})
		}
		body, _ := json.Marshal(documents)
		provider := NewGitLabCLIProviderForPlatform("https://gitlab.example/api/v4/projects/gitlab-org%2Fcli/releases", "linux/amd64").(*HTTPProvider)
		requiredVerified := false
		provider.client = &http.Client{Timeout: CatalogHTTPTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			response := func(value string) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(value))}, nil
			}
			if strings.HasSuffix(r.URL.Path, "/releases") {
				return response(string(body))
			}
			if strings.Contains(r.URL.Path, "/v2.0.0/") {
				requiredVerified = true
				return response(strings.Repeat("a", 64) + " glab_2.0.0_linux_amd64.tar.gz\n")
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		releases, latest, err := provider.Discover(ctx)
		if err != nil || latest != "2.0.0" || !requiredVerified || !containsRelease(releases, "2.0.0") {
			t.Fatalf("optional history prevented required Latest verification: latest=%q verified=%t releases=%d error=%v", latest, requiredVerified, len(releases), err)
		}
		if len(releases) != 1 || releases[0].Integrity != strings.Repeat("a", 64) {
			t.Fatalf("unverified history or missing required integrity: %+v", releases)
		}
	})
}

type budgetMiseCommand struct{ delay time.Duration }

func (m budgetMiseCommand) Run(ctx context.Context, args []string) ([]byte, error) {
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if args[0] == "latest" {
		return []byte("1.0.0"), nil
	}
	return []byte(`[{"version":"1.0.0"}]`), nil
}

func TestCatalogSharedBudgetIncludesMiseAndRetainsChecksumDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "glab", Backend: "gitlab:gitlab-org/cli"}}}}}
		p := NewGitLabCLIProviderForPlatform("https://gitlab.example/releases", "linux/amd64").(*HTTPProvider)
		p.client = &http.Client{Timeout: CatalogHTTPTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/releases") {
				select {
				case <-time.After(6 * time.Second):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				body := `[{"tag_name":"v1.0.0","released_at":"1999-01-01T00:00:00Z","assets":{"links":[{"name":"checksums","url":"/checksums"}]}}]`
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		now := time.Now()
		w := &Worker{repository: repo, providers: []ReleaseProvider{p}, config: WorkerConfig{Mise: &MiseAdapter{Command: budgetMiseCommand{delay: 11 * time.Second}}}, now: time.Now}
		claim := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", "gitlab-cli"), Refresh: CatalogRefresh{Attempts: 2, Failures: 1, Deadline: now.Add(time.Minute)}}
		w.discoverComponent(t.Context(), claim)
		if len(repo.chunks) != 1 || repo.chunks[0].Failure == nil {
			t.Fatal("shared deadline did not produce a retained failure")
		}
		d := repo.chunks[0].Failure.Diagnostic
		if d == nil || d.BeforeHTTPMS != 22000 || d.DurationMS != 30000 || d.ParentContext != "active" || d.Context != "deadline_exceeded" || d.RemainingMS != 0 || d.Attempt != 2 || d.Failures != 1 {
			t.Fatalf("lost shared budget provenance: %+v", d)
		}
		if len(d.Requests) != 2 {
			t.Fatalf("requests=%+v", d.Requests)
		}
		last := d.Requests[1]
		if last.Operation != "checksum" || last.Cause != "deadline" || last.BudgetBeforeMS != 2000 || last.DurationMS != 2000 || last.BudgetAfterMS != 0 {
			t.Fatalf("misclassified local checksum deadline: %+v", last)
		}
	})
}

func TestCatalogProviderFailureRecoversThroughExistingWorkerPublication(t *testing.T) {
	repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "glab", Backend: "gitlab:gitlab-org/cli"}}}}}
	p := NewGitLabCLIProviderForPlatform("https://gitlab.example/releases", "linux/amd64").(*HTTPProvider)
	calls := 0
	p.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, syscall.ECONNRESET
		}
		body := strings.Repeat("a", 64) + " glab_1.0.0_linux_amd64.tar.gz\n"
		if strings.HasSuffix(r.URL.Path, "/releases") {
			body = `[{"tag_name":"v1.0.0","released_at":"1999-01-01T00:00:00Z","assets":{"links":[{"name":"checksums","url":"/checksums"}]}}]`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	w := &Worker{repository: repo, providers: []ReleaseProvider{p}, config: WorkerConfig{Mise: &MiseAdapter{Command: budgetMiseCommand{}}}, now: time.Now}
	deadline := time.Now().Add(time.Minute)
	claim := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", "gitlab-cli"), Refresh: CatalogRefresh{Generation: 1, Attempts: 1, Deadline: deadline}}
	w.discoverComponent(t.Context(), claim)
	first := repo.chunks[0]
	if first.Failure == nil || first.Complete || first.Latest != nil || first.Failure.Diagnostic.Requests[0].Cause != "connection_reset" || calls != 1 {
		t.Fatalf("failed discovery published authority or retried internally: %+v calls=%d", first, calls)
	}
	// The durable owner supplies the next claim; the provider must not retry itself.
	claim.Refresh.Attempts = 2
	claim.Refresh.Failures = 1
	w.discoverComponent(t.Context(), claim)
	second := repo.chunks[1]
	if second.Failure != nil || second.Complete || second.Latest != nil || second.Continuation.PendingCore == nil || calls != 3 || repo.corePublications != 0 {
		t.Fatalf("recovery crossed publication boundary: %+v calls=%d publications=%d", second, calls, repo.corePublications)
	}
	claim.Refresh.Continuation = second.Continuation
	w.discoverComponent(t.Context(), claim)
	final := repo.chunks[2]
	if !final.Complete || final.Failure != nil || final.Latest == nil || final.Latest.Release.Integrity != strings.Repeat("a", 64) || repo.corePublications != 1 || calls != 3 || !claim.Refresh.Deadline.Equal(deadline) || claim.Refresh.Failures != 1 {
		t.Fatalf("recovery lost original budget/counters/integrity: %+v calls=%d publications=%d", final, calls, repo.corePublications)
	}
}

func TestCatalogHTTPTimeoutPreservesActiveSharedBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), CatalogChunkTimeout)
		defer cancel()
		provider := NewGitLabCLIProviderForPlatform("https://gitlab.example/releases", "linux/amd64").(*HTTPProvider)
		provider.client = &http.Client{Timeout: CatalogHTTPTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() })}
		_, _, err := provider.Discover(ctx)
		var failure *ProviderError
		if !errors.As(err, &failure) || failure.Failure.Diagnostic == nil {
			t.Fatalf("missing HTTP timeout evidence: %v", err)
		}
		d := failure.Failure.Diagnostic.Requests[0]
		if ctx.Err() != nil || d.Context != "active" || d.Cause != "timeout" || d.DurationMS != 10000 || d.BudgetAfterMS != 20000 {
			t.Fatalf("request timeout confused with owner cancellation: %+v context=%v", d, ctx.Err())
		}
	})
}

func TestCatalogParentCancellationDoesNotPublishAndRemainsObservable(t *testing.T) {
	var output strings.Builder
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "glab", Backend: "gitlab:gitlab-org/cli"}}}}}
	provider := NewGitLabCLIProviderForPlatform("https://gitlab.example/releases", "linux/amd64").(*HTTPProvider)
	ctx, cancel := context.WithCancel(t.Context())
	provider.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { cancel(); return nil, context.Canceled })}
	worker := &Worker{repository: repo, providers: []ReleaseProvider{provider}, config: WorkerConfig{Mise: &MiseAdapter{Command: budgetMiseCommand{}}}, now: time.Now}
	claim := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", "gitlab-cli"), Refresh: CatalogRefresh{Attempts: 1, Deadline: time.Now().Add(time.Minute)}}
	worker.discoverComponent(ctx, claim)
	if len(repo.chunks) != 0 || repo.corePublications != 0 {
		t.Fatal("parent cancellation published success/failure instead of lease recovery")
	}
	observed := false
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] == "component discovery request" && record["cause"] == "cancellation" && record["parent_context"] == "canceled" {
			observed = true
		}
	}
	if !observed {
		t.Fatal("lost parent cancellation diagnostics")
	}
}
