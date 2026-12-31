package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestSandboxAPIErrorRetainsOperationAndCorrelationInProductionHandler(t *testing.T) {
	var output bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Component: "manager"}, &output)
	if err != nil {
		t.Fatal(err)
	}
	if exporter != nil {
		defer exporter.Close()
	}
	handler := requestLogging(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", "aaaaaaaaaaaaaaaaaaaaaaaa")
		logRequestError(r, "delete session", errors.New("PRIVATE_CANARY https://user:PRIVATE_CANARY@host"))
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/v1/sessions/sandbox", nil))
	for _, field := range []string{`"operation":"delete_session"`, `"sandbox_id":"aaaaaaaaaaaaaaaaaaaaaaaa"`, response.Header().Get("X-Request-ID"), "error_type"} {
		if field == "" || !strings.Contains(output.String(), field) {
			t.Fatalf("missing correlation %s: %s", field, output.String())
		}
	}
	if strings.Contains(output.String(), "PRIVATE_CANARY") {
		t.Fatal("exception text reached production handler")
	}
}

type repositoryAttributionAuth struct{ browserDiagnosticRepository }

func (repositoryAttributionAuth) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{ID: "test", Scopes: []string{"repositories:read"}}, nil
}

func (repositoryAttributionAuth) TouchServiceToken(context.Context, string, time.Time) error {
	return nil
}

func TestRepositoryAttributionUsesAuthorizedCallerAndBoundedRoute(t *testing.T) {
	var logs bytes.Buffer
	identity, err := auth.NewService(repositoryAttributionAuth{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := session.NewService(mixedRecentStore{metadataHTTPStore: &metadataHTTPStore{}, ids: []string{"42"}},
		&unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	client, err := gitlab.NewClient("https://127.0.0.1:1", loggingToken("upstream-secret"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	repositoryAPI{client: repositories.NewService(client, nil), sessions: sessionAPI{service: service, auth: authAPI{service: identity}}}.register(mux)
	handler := requestLogging(slog.New(slog.NewJSONHandler(&logs, nil)), mux)
	for _, fixture := range []struct{ path, route, kind string }{
		{"/v1/repositories/42", "repository_get", authBrowser},
		{"/v1/repositories/recent", "repository_recent", authService},
	} {
		logs.Reset()
		request := httptest.NewRequest(http.MethodGet, fixture.path, nil)
		request.Header.Set("User-Agent", "raw-agent-canary")
		if fixture.kind == authBrowser {
			request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "raw-cookie-canary"})
		} else {
			request.Header.Set("Authorization", "Bearer raw-token-canary")
		}
		handler.ServeHTTP(httptest.NewRecorder(), request)
		output := logs.String()
		if !strings.Contains(output, `"repository_route":"`+fixture.route+`"`) ||
			!strings.Contains(output, `"auth_kind":"`+fixture.kind+`"`) ||
			strings.Contains(output, "canary") || strings.Contains(output, "upstream-secret") {
			t.Fatalf("unexpected repository attribution: %s", output)
		}
	}
}

type loggingToken string

func (token loggingToken) GitLabToken(context.Context, string) (string, error) {
	return string(token), nil
}

func TestRepositoryDiagnosticsKeepRequestIDAndRedactSecrets(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	client, err := gitlab.NewClient("https://127.0.0.1:1", loggingToken("token-control-string"))
	if err != nil {
		t.Fatal(err)
	}
	handler := requestLogging(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = observeRepositoryRequests(r, "repository_list")
		_, _, _ = client.SearchProjects(r.Context(), "owner", "private-query-control-string", 1, 20)
		w.WriteHeader(http.StatusNoContent)
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/repositories?search=private-query-control-string", nil))
	requestID := recorder.Header().Get("X-Request-ID")
	output := logs.String()
	if requestID == "" || strings.Count(output, requestID) != 4 {
		t.Fatalf("request ID %q is not shared by credential and upstream logs: %s", requestID, output)
	}
	for _, secret := range []string{"token-control-string", "private-query-control-string", "PRIVATE-TOKEN"} {
		if strings.Contains(output, secret) {
			t.Fatalf("logs leaked %q: %s", secret, output)
		}
	}
	for _, field := range []string{`"repository_route":"repository_list"`, `"auth_kind":"unknown"`, `"operation":"search"`, `"has_search":true`, `"outcome":"transport_error"`} {
		if !strings.Contains(output, field) {
			t.Fatalf("logs lack %s: %s", field, output)
		}
	}
}

func TestPerformanceGroupsAndFirstWrite(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/workspace/stream": "workspace", "/v1/terminals/PRIVATE/attach": "attach",
		"/v1/conversations/PRIVATE/events": "events", "/v1/executions/PRIVATE/stream": "execution",
		"/v1/conversations/PRIVATE/history":                   "history",
		"/v1/conversations/PRIVATE/history/42/file":           "history",
		"/v1/conversations/PRIVATE/history-preview":           "conversations",
		"/v1/conversations/PRIVATE/questions":                 "questions",
		"/v1/conversations/PRIVATE/questions/7/images/0":      "questions",
		"/v1/conversations/PRIVATE/merge-requests":            "questions",
		"/v1/conversations/PRIVATE/merge-requests/7/pipeline": "questions",
		"/v1/sessions/PRIVATE/resources/events":               "events",
		"/v1/sessions/PRIVATE/conversations":                  "conversations",
		"/v1/sessions/PRIVATE/conversations/42":               "conversations",
		"/v1/sessions/PRIVATE/conversations-extra":            "sessions",
		"/v1/settings/sandbox-limits":                         "limits",
		"/v1/settings/updates":                                "updates", "/api/v1/voice/transcriptions": "voice",
		"/v1/repositories/PRIVATE": "repositories", "/v1/PRIVATE": "other",
		"/assets/PRIVATE.js": "assets", "/workspace/sandboxes/PRIVATE": "page",
	} {
		if got := performanceGroup(path); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
	for _, method := range []string{"header", "body", "flush"} {
		w := &trafficResponse{ResponseWriter: httptest.NewRecorder(), measure: true}
		status := 200
		switch method {
		case "header":
			status = 201
			w.WriteHeader(status)
		case "body":
			_, _ = w.Write([]byte("data"))
		case "flush":
			w.Flush()
		}
		first := w.first
		before := w.bytes
		_, _ = w.Write([]byte("more"))
		if first.IsZero() || first != w.first || w.status != status || w.bytes != before+4 {
			t.Fatal(method, w)
		}
	}
}
