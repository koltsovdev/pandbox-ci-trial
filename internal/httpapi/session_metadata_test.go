package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

type metadataHTTPStore struct {
	session.Repository
	record       session.Record
	err          error
	candidates   int
	readFailures int
}

func (s *metadataHTTPStore) SessionByID(_ context.Context, id string) (session.Record, error) {
	if s.readFailures > 0 {
		s.readFailures--
		return session.Record{}, errors.New("session read unavailable")
	}
	if id != s.record.ID {
		return session.Record{}, session.ErrNotFound
	}
	return s.record, nil
}
func (*metadataHTTPStore) InstallationID(ctx context.Context) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		return "", errors.New("missing read deadline")
	}
	return "existing-installation", nil
}
func (s *metadataHTTPStore) UpdateSessionAgentSelection(_ context.Context, owner, id string, value session.AgentSelection, expected int64, _ time.Time) (session.Record, error) {
	if id != s.record.ID || owner != s.record.OwnerID {
		return session.Record{}, session.ErrNotFound
	}
	return s.record, s.err
}
func (s *metadataHTTPStore) RecentRepositories(_ context.Context, owner string, after *session.RecentRepository, limit int) ([]session.RecentRepository, error) {
	if owner != "owner" {
		return nil, errors.New("wrong owner")
	}
	start := 1
	if after != nil {
		v, _ := strconv.Atoi(after.RepositoryID)
		start = v + 1
	}
	rows := []session.RecentRepository{}
	for i := start; i <= s.candidates && len(rows) < limit; i++ {
		rows = append(rows, session.RecentRepository{RepositoryID: strconv.Itoa(i), FirstWorkReadyAt: time.Unix(int64(s.candidates-i), 0)})
	}
	return rows, nil
}

type metadataTokenStore struct {
	auth.Repository
	scopes []string
}

func (s *metadataTokenStore) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{ID: "test", Scopes: s.scopes}, nil
}
func (*metadataTokenStore) TouchServiceToken(context.Context, string, time.Time) error { return nil }

type recentHTTPCatalog struct {
	inaccessible   int
	inaccessibleID int64
	failure        error
	failureID      int64
	calls          atomic.Int32
	active, max    atomic.Int32
}

func (c *recentHTTPCatalog) SearchProjects(context.Context, string, string, int, int) ([]gitlab.Project, *int, error) {
	return nil, nil, errors.New("not used")
}

func (c *recentHTTPCatalog) Project(_ context.Context, _ string, id int64) (gitlab.Project, error) {
	c.calls.Add(1)
	active := c.active.Add(1)
	defer c.active.Add(-1)
	for old := c.max.Load(); active > old; old = c.max.Load() {
		if c.max.CompareAndSwap(old, active) {
			break
		}
	}
	if c.failure != nil {
		return gitlab.Project{}, c.failure
	}
	if id == c.failureID {
		return gitlab.Project{}, gitlab.ErrRateLimited
	}
	if id <= int64(c.inaccessible) || id == c.inaccessibleID {
		return gitlab.Project{}, gitlab.ErrResourceNotFound
	}
	return gitlab.Project{ID: id, PathWithNamespace: fmt.Sprintf("group/project-%d", id)}, nil
}

func TestRecentRepositoriesHTTPDoesNotAuthorizeBeyondRequestedResults(t *testing.T) {
	store := &metadataHTTPStore{candidates: 6}
	catalog := &recentHTTPCatalog{failureID: 6}
	handler := metadataHTTPHandler(t, store, []string{"repositories:read"}, catalog)
	request := httptest.NewRequest(http.MethodGet, "/v1/repositories/recent?limit=5", nil)
	request.Header.Set("Authorization", "Bearer fixture-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"1"`) || !strings.Contains(response.Body.String(), `"id":"5"`) || strings.Contains(response.Body.String(), `"id":"6"`) {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	if calls := catalog.calls.Load(); calls != 5 {
		t.Fatalf("authorized %d candidates, want exactly 5", calls)
	}
}

func TestRecentRepositoriesHTTPConsumesOnlyCandidatesInEachBoundedBatch(t *testing.T) {
	store := &metadataHTTPStore{candidates: 8}
	catalog := &recentHTTPCatalog{inaccessibleID: 2}
	handler := metadataHTTPHandler(t, store, []string{"repositories:read"}, catalog)
	request := httptest.NewRequest(http.MethodGet, "/v1/repositories/recent?limit=5", nil)
	request.Header.Set("Authorization", "Bearer fixture-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	want := []string{`"id":"1"`, `"id":"3"`, `"id":"4"`, `"id":"5"`, `"id":"6"`}
	if response.Code != http.StatusOK {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	last := -1
	for _, item := range want {
		index := strings.Index(response.Body.String(), item)
		if index <= last {
			t.Fatalf("results are missing or out of order: %s", response.Body.String())
		}
		last = index
	}
	if calls := catalog.calls.Load(); calls != 6 {
		t.Fatalf("authorized %d candidates, want 6 after excluding one inaccessible candidate", calls)
	}
}

func metadataHTTPHandler(t *testing.T, store *metadataHTTPStore, scopes []string, catalog *recentHTTPCatalog) http.Handler {
	t.Helper()
	service, err := session.NewService(store, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := auth.NewService(&metadataTokenStore{scopes: scopes})
	if err != nil {
		t.Fatal(err)
	}
	api := sessionAPI{service: service, auth: authAPI{service: identity}}
	mux := http.NewServeMux()
	api.register(mux)
	if catalog != nil {
		repositoryAPI{client: repositories.NewService(catalog, nil), sessions: api}.register(mux)
	}
	return mux
}

func TestSessionMetadataHTTPScopesValidationAndConflict(t *testing.T) {
	store := &metadataHTTPStore{record: session.Record{ID: "sandbox", OwnerID: "owner", LaunchMode: session.LaunchHeadless, AgentSelectionRevision: 8, ViewRevision: 12}}
	for _, test := range []struct {
		name, method, path, body, scope, code string
		status                                int
	}{
		{"identity", http.MethodGet, "/v1/instance", "", "sessions:read", "existing-installation", 200},
		{"identity-scope", http.MethodGet, "/v1/instance", "", "repositories:read", "unauthorized", 401},
		{"selection-scope", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol","effort":"high"},"expected_revision":8}`, "sessions:read", "unauthorized", 401},
		{"missing-revision", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol","effort":"high"}}`, "sessions:write", "invalid_request", 400},
		{"missing-effort", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol"},"expected_revision":8}`, "sessions:write", "invalid_request", 400},
		{"unknown-field", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol","effort":"high","token":"secret"},"expected_revision":8}`, "sessions:write", "invalid_json", 400},
		{"not-found", http.MethodPatch, "/v1/sessions/other/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol","effort":"high"},"expected_revision":8}`, "sessions:write", "not_found", 404},
		{"unsupported-model", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-unknown","effort":"high"},"expected_revision":8}`, "sessions:write", "unsupported_agent_selection", 400},
		{"unsupported-effort", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"claude","model":"claude-opus-5-5","effort":"ultra"},"expected_revision":8}`, "sessions:write", "unsupported_agent_selection", 400},
		{"conflict", http.MethodPatch, "/v1/sessions/sandbox/agent-selection", `{"agent_selection":{"kind":"codex","model":"gpt-6.1-sol","effort":"high"},"expected_revision":1}`, "sessions:write", `"current_revision":8`, 409},
	} {
		t.Run(test.name, func(t *testing.T) {
			store.err = session.ErrSelectionConflict
			handler := metadataHTTPHandler(t, store, []string{test.scope}, nil)
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) {
				t.Fatalf("response=%d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestRetiredSelectionReplayReadFailureIsRetryable(t *testing.T) {
	retired, base := session.AgentSelection{Kind: "claude", Model: "claude-opus-4-8", Effort: "high"}, int64(7)
	store := &metadataHTTPStore{readFailures: 1, record: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, AgentSelection: &retired, AgentSelectionRevision: 8, AgentSelectionUpdateBase: &base}}
	handler := metadataHTTPHandler(t, store, []string{"sessions:write"}, nil)
	body := `{"agent_selection":{"kind":"claude","model":"claude-opus-4-8","effort":"high"},"expected_revision":7}`
	for _, want := range []struct {
		status int
		code   string
	}{{503, "agent_selection_unavailable"}, {200, `"agent_selection_revision":8`}} {
		request := httptest.NewRequest(http.MethodPatch, "/v1/sessions/sandbox/agent-selection", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer fixture-token")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want.status || !strings.Contains(response.Body.String(), want.code) {
			t.Fatalf("response=%d %s, want %d %s", response.Code, response.Body.String(), want.status, want.code)
		}
	}
}

func TestRecentRepositoriesHTTPContinuesPastInaccessiblePages(t *testing.T) {
	store := &metadataHTTPStore{candidates: 225}
	catalog := &recentHTTPCatalog{inaccessible: 220}
	handler := metadataHTTPHandler(t, store, []string{"repositories:read"}, catalog)
	request := httptest.NewRequest(http.MethodGet, "/v1/repositories/recent?limit=5", nil)
	request.Header.Set("Authorization", "Bearer fixture-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"id":"221"`) || !strings.Contains(response.Body.String(), `"id":"225"`) || catalog.max.Load() > 3 {
		t.Fatalf("response=%d %s concurrency=%d", response.Code, response.Body.String(), catalog.max.Load())
	}
}

func TestRecentRepositoriesHTTPDoesNotHideDependencyFailures(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"authorization", gitlab.ErrAuthorizationRejected}, {"rate-limit", gitlab.ErrRateLimited}, {"timeout", context.DeadlineExceeded}, {"upstream-5xx", errors.New("dependency failure")},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := metadataHTTPHandler(t, &metadataHTTPStore{candidates: 5}, []string{"repositories:read"}, &recentHTTPCatalog{failure: test.err})
			request := httptest.NewRequest(http.MethodGet, "/v1/repositories/recent", nil)
			request.Header.Set("Authorization", "Bearer fixture-token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != 503 || !strings.Contains(response.Body.String(), "repository_history_unavailable") || strings.Contains(response.Body.String(), `"repositories"`) {
				t.Fatalf("response=%d %s", response.Code, response.Body.String())
			}
		})
	}
}
