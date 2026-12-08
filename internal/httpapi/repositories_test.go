package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

type fixedCatalog struct {
	page repositories.Page
	err  error
	get  func(string) (repositories.Repository, error)
}

func (c fixedCatalog) List(context.Context, string, string, int, int) (repositories.Page, error) {
	return c.page, c.err
}

func (c fixedCatalog) Get(_ context.Context, _ string, id string) (repositories.Repository, error) {
	return c.get(id)
}

func repositoryHandler(t *testing.T, store session.Repository, catalog RepositoryCatalog) http.Handler {
	t.Helper()
	service, err := session.NewService(store, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewService(&metadataTokenStore{scopes: []string{"repositories:read"}})
	if err != nil {
		t.Fatal(err)
	}
	api := sessionAPI{service: service, auth: authAPI{service: identity}}
	mux := http.NewServeMux()
	repositoryAPI{client: catalog, sessions: api}.register(mux)
	return mux
}

func serveRepositories(handler http.Handler, path string, logs *bytes.Buffer) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer fixture-token")
	if logs != nil {
		logger := slog.New(slog.NewJSONHandler(logs, nil))
		request = request.WithContext(context.WithValue(request.Context(), loggerContextKey{}, logger))
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestRepositoryListHTTPContract(t *testing.T) {
	store := &metadataHTTPStore{}
	two := 2
	page := repositories.Page{
		Repositories:      []repositories.Repository{{ID: "github:7", Source: "github", Name: "app", PathWithNamespace: "octo/app", DefaultBranch: "main", CloneURL: "https://github.com/octo/app.git"}},
		NextPage:          &two,
		IncompleteSources: []string{"gitlab"},
		Outcomes:          []repositories.SourceOutcome{{Source: "gitlab", Outcome: repositories.OutcomeLimited}, {Source: "github", Outcome: repositories.OutcomeComplete}},
	}
	var logs bytes.Buffer
	response := serveRepositories(repositoryHandler(t, store, fixedCatalog{page: page}), "/v1/repositories?page=1&per_page=1", &logs)
	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(body, `"id":"github:7"`) || !strings.Contains(body, `"source":"github"`) || !strings.Contains(body, `"next_page":2`) || !strings.Contains(body, `"incomplete_sources":["gitlab"]`) || strings.Contains(body, "clone") || strings.Contains(body, "https://") {
		t.Fatalf("response = %d %s", response.Code, body)
	}
	if !strings.Contains(logs.String(), `"event":"repository_source_limited"`) || strings.Contains(logs.String(), "api_operation_failed") {
		t.Fatalf("a limit must be logged as a limit, not a failure: %s", logs.String())
	}
	logs.Reset()
	failed := repositories.Page{Outcomes: []repositories.SourceOutcome{{Source: "gitlab", Outcome: repositories.OutcomeFailed, Err: errors.New("GitLab returned status 500")}}}
	response = serveRepositories(repositoryHandler(t, store, fixedCatalog{page: failed, err: repositories.ErrUnavailable}), "/v1/repositories", &logs)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" || !strings.Contains(logs.String(), "api_operation_failed") || strings.Contains(logs.String(), "repository_source_limited") {
		t.Fatalf("all sources failed: %d %s logs=%s", response.Code, response.Body.String(), logs.String())
	}
	response = serveRepositories(repositoryHandler(t, store, fixedCatalog{err: repositories.ErrInvalidRequest}), "/v1/repositories?page=51&per_page=20", nil)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid page: %d", response.Code)
	}
	// Zero connected sources: 200 and an empty list.
	empty := repositories.NewService(&httpGitLab{notConnected: true}, &httpGitHub{notConnected: true})
	response = serveRepositories(repositoryHandler(t, store, empty), "/v1/repositories", nil)
	if response.Code != http.StatusOK || response.Body.String() != `{"repositories":[],"next_page":null,"incomplete_sources":[]}`+"\n" {
		t.Fatalf("no sources: %d %q", response.Code, response.Body.String())
	}
}

func TestRepositoryGetHTTPMapsSourceOutcomes(t *testing.T) {
	catalog := fixedCatalog{get: func(id string) (repositories.Repository, error) {
		switch id {
		case "github:7":
			return repositories.Repository{ID: id, Source: "github", PathWithNamespace: "octo/app", CloneURL: "https://github.com/octo/app.git"}, nil
		case "github:8":
			return repositories.Repository{}, repositories.ErrNotConnected
		case "9":
			return repositories.Repository{}, repositories.ErrNotFound
		case "10":
			return repositories.Repository{}, errors.New("GitLab returned status 502")
		case "11":
			return repositories.Repository{}, &gitlab.RateLimitError{RetryAt: time.Now().Add(time.Minute)}
		}
		return repositories.Repository{}, repositories.ErrInvalidID
	}}
	handler := repositoryHandler(t, &metadataHTTPStore{}, catalog)
	for path, want := range map[string]int{"/v1/repositories/github:7": 200, "/v1/repositories/github%3A7": 200, "/v1/repositories/github:8": 404, "/v1/repositories/9": 404, "/v1/repositories/10": 502, "/v1/repositories/11": 429, "/v1/repositories/garbage": 400} {
		response := serveRepositories(handler, path, nil)
		if response.Code != want || strings.Contains(response.Body.String(), "https://") {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
		if want == 429 && (response.Header().Get("Retry-After") != "60" || !strings.Contains(response.Body.String(), "gitlab_rate_limited")) {
			t.Fatalf("rate limit: headers=%v body=%s", response.Header(), response.Body.String())
		}
	}
}

type displayCatalog struct{ fixedCatalog }

func (displayCatalog) GetMetadata(context.Context, string, string) (repositories.Repository, error) {
	return repositories.Repository{ID: "42", Name: "cached display"}, nil
}

func TestRepositoryHTTPAllowsCachedMetadataOnlyForBrowserDisplay(t *testing.T) {
	identity, err := auth.NewService(repositoryAttributionAuth{})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	repositoryAPI{client: displayCatalog{fixedCatalog{get: func(id string) (repositories.Repository, error) {
		return repositories.Repository{ID: id, Name: "live access"}, nil
	}}}, sessions: sessionAPI{auth: authAPI{service: identity}}}.register(mux)
	for _, fixture := range []struct {
		name             string
		browser, display bool
		want             string
	}{
		{"browser only", true, false, "live access"},
		{"browser display", true, true, "cached display"},
		{"bearer display", false, true, "live access"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/repositories/42", nil)
			if fixture.browser {
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-test"})
			} else {
				req.Header.Set("Authorization", "Bearer service-test")
			}
			if fixture.display {
				req.Header.Set("X-Pandbox-Repository-Purpose", "display")
			}
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), fixture.want) {
				t.Fatalf("repository read = %d %s", response.Code, response.Body.String())
			}
		})
	}
}

// mixedRecentStore returns recent repository IDs of both sources, newest first.
type mixedRecentStore struct {
	*metadataHTTPStore
	ids []string
}

func (s mixedRecentStore) RecentRepositories(_ context.Context, _ string, after *session.RecentRepository, limit int) ([]session.RecentRepository, error) {
	rows := []session.RecentRepository{}
	started := after == nil
	for i, id := range s.ids {
		if !started {
			started = id == after.RepositoryID
			continue
		}
		if len(rows) < limit {
			rows = append(rows, session.RecentRepository{RepositoryID: id, FirstWorkReadyAt: time.Unix(int64(len(s.ids)-i), 0)})
		}
	}
	return rows, nil
}

type httpGitLab struct {
	notConnected bool
	err          error
}

func (g *httpGitLab) SearchProjects(context.Context, string, string, int, int) ([]gitlab.Project, *int, error) {
	if g.notConnected {
		return nil, nil, fmt.Errorf("load: %w", credentials.ErrNotFound)
	}
	return nil, nil, g.err
}

func (g *httpGitLab) Project(_ context.Context, _ string, id int64) (gitlab.Project, error) {
	if g.notConnected {
		return gitlab.Project{}, fmt.Errorf("load: %w", credentials.ErrNotFound)
	}
	if g.err != nil {
		return gitlab.Project{}, g.err
	}
	return gitlab.Project{ID: id, PathWithNamespace: fmt.Sprintf("group/p%d", id), DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/p.git"}, nil
}

type httpGitHub struct {
	notConnected bool
	err          error
}

func (g *httpGitHub) ListRepositories(context.Context, string, int) ([]github.Repository, bool, error) {
	if g.notConnected {
		return nil, false, fmt.Errorf("load: %w", credentials.ErrNotFound)
	}
	return nil, false, g.err
}

func (g *httpGitHub) Repository(_ context.Context, _ string, id int64) (github.Repository, error) {
	if g.notConnected {
		return github.Repository{}, fmt.Errorf("load: %w", credentials.ErrNotFound)
	}
	if g.err != nil {
		return github.Repository{}, g.err
	}
	if id == 404 {
		return github.Repository{}, github.ErrResourceNotFound
	}
	return github.Repository{ID: id, FullName: fmt.Sprintf("octo/r%d", id), DefaultBranch: "main", CloneURL: "https://github.com/octo/r.git"}, nil
}

func TestRecentRepositoriesHTTPMixesSourcesByID(t *testing.T) {
	store := mixedRecentStore{metadataHTTPStore: &metadataHTTPStore{}, ids: []string{"github:9", "1", "github:404", "2"}}
	ids := func(body []byte) string {
		var decoded struct {
			Repositories []struct {
				ID, Source string
			} `json:"repositories"`
			Incomplete []string `json:"incomplete_sources"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		parts := []string{}
		for _, repository := range decoded.Repositories {
			parts = append(parts, repository.Source+"="+repository.ID)
		}
		return strings.Join(parts, ",") + "|" + strings.Join(decoded.Incomplete, ",")
	}
	for _, test := range []struct {
		name   string
		gitHub *httpGitHub
		gitLab *httpGitLab
		code   int
		want   string
	}{
		{name: "both connected", gitHub: &httpGitHub{}, gitLab: &httpGitLab{}, code: 200, want: "github=github:9,gitlab=1,gitlab=2|"},
		{name: "GitHub disconnected disappears", gitHub: &httpGitHub{notConnected: true}, gitLab: &httpGitLab{}, code: 200, want: "gitlab=1,gitlab=2|"},
		{name: "GitHub failing is incomplete", gitHub: &httpGitHub{err: errors.New("GitHub returned status 502")}, gitLab: &httpGitLab{}, code: 200, want: "gitlab=1,gitlab=2|github"},
		{name: "no source answered", gitHub: &httpGitHub{err: errors.New("down")}, gitLab: &httpGitLab{err: errors.New("down")}, code: 503},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := repositoryHandler(t, store, repositories.NewService(test.gitLab, test.gitHub))
			response := serveRepositories(handler, "/v1/repositories/recent?limit=5", nil)
			if response.Code != test.code {
				t.Fatalf("status = %d %s", response.Code, response.Body.String())
			}
			if test.code == 200 && ids(response.Body.Bytes()) != test.want {
				t.Fatalf("recent = %s, want %s", ids(response.Body.Bytes()), test.want)
			}
		})
	}
}
