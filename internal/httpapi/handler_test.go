package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type dependencyCheckFunc func(context.Context) error

func (f dependencyCheckFunc) Check(ctx context.Context) error {
	return f(ctx)
}

func readyHandlerConfig(readiness *Readiness, webDir string) HandlerConfig {
	return HandlerConfig{
		Readiness:              readiness,
		Dependencies:           dependencyCheckFunc(func(context.Context) error { return nil }),
		DependencyCheckTimeout: time.Second,
		WebDir:                 webDir,
	}
}

func TestHandlerHealthAndReadiness(t *testing.T) {
	readiness := NewReadiness()
	handler, err := NewHandler(readyHandlerConfig(readiness, ""))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	tests := []struct {
		name       string
		path       string
		ready      bool
		wantStatus int
		wantBody   string
	}{
		{name: "liveness before ready", path: "/health", wantStatus: http.StatusOK, wantBody: "{\"status\":\"ok\"}\n"},
		{name: "readiness before ready", path: "/ready", wantStatus: http.StatusServiceUnavailable, wantBody: "{\"status\":\"not_ready\"}\n"},
		{name: "readiness after ready", path: "/ready", ready: true, wantStatus: http.StatusOK, wantBody: "{\"status\":\"ready\"}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			readiness.SetReady(tt.ready)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tt.path, nil))

			if recorder.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
			if recorder.Body.String() != tt.wantBody {
				t.Errorf("body = %q, want %q", recorder.Body.String(), tt.wantBody)
			}
			for _, header := range []string{"Content-Security-Policy", "Referrer-Policy", "X-Content-Type-Options", "X-Frame-Options"} {
				if recorder.Header().Get(header) == "" {
					t.Errorf("security header %s is missing", header)
				}
			}
		})
	}
}

func TestHandlerReadinessChecksDependencies(t *testing.T) {
	readiness := NewReadiness()
	readiness.SetReady(true)
	dependencyErr := errors.New("MongoDB unavailable")
	handler, err := NewHandler(HandlerConfig{
		Readiness: readiness,
		Dependencies: dependencyCheckFunc(func(context.Context) error {
			return dependencyErr
		}),
		DependencyCheckTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
}

func TestHandlerReadinessBoundsDependencyCheck(t *testing.T) {
	readiness := NewReadiness()
	readiness.SetReady(true)
	handler, err := NewHandler(HandlerConfig{
		Readiness: readiness,
		Dependencies: dependencyCheckFunc(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}),
		DependencyCheckTimeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
}

func TestNewHandlerRequiresReadiness(t *testing.T) {
	if _, err := NewHandler(HandlerConfig{}); err == nil {
		t.Fatal("NewHandler() error = nil, want error")
	}
	if _, err := NewHandler(HandlerConfig{Readiness: NewReadiness()}); err == nil {
		t.Fatal("NewHandler() without dependency checker error = nil, want error")
	}
	if _, err := NewHandler(HandlerConfig{
		Readiness:    NewReadiness(),
		Dependencies: dependencyCheckFunc(func(context.Context) error { return nil }),
	}); err == nil {
		t.Fatal("NewHandler() without dependency timeout error = nil, want error")
	}
}

func TestTerminalAttachRejectsUnsupportedWebSocketProtocolWithoutTouchingSession(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/v1/terminals/terminal/attach?client_id=browser&intent=attach&access=control", nil)
	request.Header.Set("Sec-WebSocket-Protocol", "pandbox.terminal.v1")
	recorder := httptest.NewRecorder()
	(terminalAPI{}).attach(recorder, request)
	if recorder.Code != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUpgradeRequired)
	}
	if !strings.Contains(recorder.Body.String(), "terminal_client_upgrade_required") || !strings.Contains(recorder.Body.String(), terminalSubprotocol) {
		t.Fatalf("unexpected upgrade response: %s", recorder.Body.String())
	}
}

func TestWorkspaceStreamRejectsUnsupportedWebSocketProtocolWithoutLoadingState(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/v1/workspace/stream", nil)
	request.Header.Set("Authorization", "Bearer opaque")
	request.Header.Set("Sec-WebSocket-Protocol", "pandbox.workspace.v0")
	recorder := httptest.NewRecorder()
	(workspaceAPI{}).stream(recorder, request)
	if recorder.Code != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUpgradeRequired)
	}
	if !strings.Contains(recorder.Body.String(), "workspace_client_upgrade_required") || !strings.Contains(recorder.Header().Get("Sec-WebSocket-Protocol"), "pandbox.workspace.v1") {
		t.Fatalf("unexpected upgrade response: header=%q body=%s", recorder.Header().Get("Sec-WebSocket-Protocol"), recorder.Body.String())
	}
}

func TestHandlerServesSPA(t *testing.T) {
	webDir := t.TempDir()
	const index = `<!doctype html><div id="root"></div><script type="module" src="/assets/app.js"></script>`
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte(index), 0o600); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.Mkdir(filepath.Join(webDir, "assets"), 0o700); err != nil {
		t.Fatalf("create assets directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "assets", "app.js"), []byte("console.log('pandbox')"), 0o600); err != nil {
		t.Fatalf("write asset: %v", err)
	}

	handler, err := NewHandler(readyHandlerConfig(NewReadiness(), webDir))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	tests := []struct {
		name     string
		path     string
		wantBody string
	}{
		{name: "existing asset", path: "/assets/app.js", wantBody: "console.log('pandbox')"},
		{name: "client route falls back to index", path: "/sessions/new", wantBody: index},
		{name: "workspace", path: "/workspace", wantBody: index},
		{name: "sandbox", path: "/workspace/sandboxes/sandbox-1", wantBody: index},
		{name: "terminal", path: "/workspace/sandboxes/sandbox-1/tabs/tab-1", wantBody: index},
		{name: "account", path: "/settings/account", wantBody: index},
		{name: "profiles", path: "/settings/profiles", wantBody: index},
		{name: "integrations", path: "/settings/integrations", wantBody: index},
		{name: "statistics", path: "/settings/statistics", wantBody: index},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", recorder.Code)
			}
			if !strings.Contains(recorder.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", recorder.Body.String(), tt.wantBody)
			}
		})
	}
}

func TestHandlerDoesNotServeSPAForUnknownAPIRoutes(t *testing.T) {
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<h1>pandbox ui</h1>"), 0o600); err != nil {
		t.Fatalf("write index: %v", err)
	}
	handler, err := NewHandler(readyHandlerConfig(NewReadiness(), webDir))
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	for _, route := range []string{"/api/v1/typo", "/v1/typo", "/api/v1/settings/statistics", "/v1/workspace/sandboxes/sandbox-1/tabs/tab-1"} {
		t.Run(route, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, route, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNotFound)
			}
			if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", contentType)
			}
			if strings.Contains(recorder.Body.String(), "pandbox ui") || !strings.Contains(recorder.Body.String(), `"code":"not_found"`) {
				t.Errorf("body = %q, want API not-found response", recorder.Body.String())
			}
		})
	}
}

func TestLifecycleCancellationRejectsNewRequests(t *testing.T) {
	lifecycle, stop := context.WithCancel(context.Background())
	stop()
	called := false
	handler := withLifecycleContext(lifecycle, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/sessions", nil))
	if recorder.Code != http.StatusServiceUnavailable || called {
		t.Fatalf("status=%d downstream_called=%v", recorder.Code, called)
	}
}

func TestAuthMutationRejectsBearerBeforeBrowserCredentialEvaluation(t *testing.T) {
	called := false
	handler := (authAPI{publicOrigin: "https://pandbox.example"}).mutation(func(http.ResponseWriter, *http.Request) { called = true })
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	request.Header.Set("Origin", "https://pandbox.example")
	request.Header.Set("Authorization", "Bearer service-token")
	request.AddCookie(&http.Cookie{Name: "pandbox_session", Value: "browser-session"})
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	if recorder.Code != http.StatusBadRequest || called || !strings.Contains(recorder.Body.String(), `"code":"ambiguous_credentials"`) {
		t.Fatalf("response=%d %s downstream=%v", recorder.Code, recorder.Body.String(), called)
	}
}

func TestSessionAPIRejectsLegacyToolsPayload(t *testing.T) {
	service, err := session.NewService(&unavailableVersionRepository{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(`{"tools":[{"name":"codex","version":"removed","full_access":false}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "removed-version")
	recorder := httptest.NewRecorder()
	sessionAPI{service: service}.create(recorder, request, "owner")
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"code":"invalid_json"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestSessionAPIMapsSandboxLimitToTypedConflict(t *testing.T) {
	service, err := session.NewService(&sandboxLimitRepository{}, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	service.SetEnvironmentProfiles(readyProfileRepository{})
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(`{"profile_id":"default","profile_revision":1}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "over-limit")
	recorder := httptest.NewRecorder()
	sessionAPI{service: service}.create(recorder, request, "owner")
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), `"code":"sandbox_limit_reached"`) || !strings.Contains(recorder.Body.String(), `"limit":32`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

type unavailableVersionRepository struct{ session.Repository }

func (*unavailableVersionRepository) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}

type unusedSandboxRuntime struct{ appRuntime.SandboxRuntime }

type sandboxLimitRepository struct {
	session.Repository
	session.LifecycleRepository
}

type readyProfileRepository struct{}

func (readyProfileRepository) EnvironmentProfile(_ context.Context, _, id string) (environment.Profile, error) {
	if id != environment.DefaultProfileID {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	resolution := environment.Resolution{WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}, Platform: "linux/amd64", BuildContract: environment.LegacyWorkspaceBuildContract, Tools: []environment.Tool{}, Services: []environment.Service{}}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	profile := environment.Profile{ID: id, Revision: 1, Status: "ready", Desired: &resolution, Ready: &resolution}
	profile.PublishedDefinition = profile.Definition.PublicationDefinition()
	return profile, nil
}

func (*sandboxLimitRepository) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}

func (*sandboxLimitRepository) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}

func (*sandboxLimitRepository) InsertSessionIntent(context.Context, session.Record, int) (session.LifecycleWriteOutcome, error) {
	return "", &session.SandboxLimitError{Limit: session.DefaultSandboxLimit}
}

func (*sandboxLimitRepository) InsertSessionIntentRecord(context.Context, session.Record, int) (session.Record, session.LifecycleWriteOutcome, error) {
	return session.Record{}, "", &session.SandboxLimitError{Limit: session.DefaultSandboxLimit}
}

type unusedProvisioner struct{}

func (unusedProvisioner) Prepare(context.Context, session.Record) error { return nil }

type unavailableVersionResolver struct{}

func (unavailableVersionResolver) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "", nil, session.ErrToolUnavailable
}

type staticImageResolver struct{}

func (staticImageResolver) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "base-image", nil, nil
}

func (unusedSandboxRuntime) VerifyLocalImage(context.Context, artifact.LocalImage) error { return nil }

type creationHTTPRepo struct {
	session.Repository
	calls    int
	marker   *session.CreationReservation
	accepted *session.Record
	err      error
}

func (s *creationHTTPRepo) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	if s.marker != nil {
		return session.Record{}, s.marker
	}
	return session.Record{}, session.ErrNotFound
}

func (s *creationHTTPRepo) ResolveSessionCreation(_ context.Context, owner, key, fingerprint string) (session.Record, error) {
	s.calls++
	if s.err != nil {
		return session.Record{}, s.err
	}
	if s.accepted != nil {
		return *s.accepted, nil
	}
	if s.marker == nil {
		s.marker = &session.CreationReservation{OwnerID: owner, RequestFingerprint: fingerprint}
	}
	return session.Record{}, s.marker
}

func resolveCreationResponseSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	data, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("openapi.json", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("openapi.json#/paths/~1v1~1sessions~1resolve-creation/post/responses/200/content/application~1json/schema")
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestSessionAPIResolveCreation(t *testing.T) {
	const path = "/v1/sessions/resolve-creation"
	const body = `{"profile_id":"default","profile_revision":7,"release_id":"private-release"}`
	const origin = "https://example.com"
	publicOrigin := origin
	schema := resolveCreationResponseSchema(t)
	repo := &creationHTTPRepo{}
	service, err := session.NewService(repo, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	send := func(route, content, media, scope, site string, cookie bool, want int) string {
		t.Helper()
		var credentials auth.Repository = browserDiagnosticRepository{}
		if scope != "" {
			credentials = &metadataTokenStore{scopes: []string{scope}}
		}
		authentication, err := auth.NewService(credentials)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		sessionAPI{service: service, auth: authAPI{service: authentication, publicOrigin: publicOrigin}}.register(mux)
		r := httptest.NewRequest("POST", route, strings.NewReader(content))
		if cookie {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "cookie"})
		}
		if scope != "" {
			r.Header.Set("Authorization", "Bearer service-token")
		}
		r.Header.Set("Origin", site)
		r.Header.Set("Idempotency-Key", "private-creation-key")
		r.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		requestLogging(slog.New(slog.NewJSONHandler(&output, nil)), mux).ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body.String())
		}
		if route == path && w.Code == http.StatusOK {
			response, err := jsonschema.UnmarshalJSON(bytes.NewReader(w.Body.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(response); err != nil {
				t.Fatalf("response violates the OpenAPI contract: %v", err)
			}
		}
		return strings.TrimSpace(w.Body.String())
	}
	const media = "application/json"
	const write = "sessions:write"
	send(path, body, media, "sessions:read", "", false, 401)
	send(path, body, media, write, origin, true, 400)
	send(path, body, media, "", "https://untrusted.example", true, 403)
	send(path, body, media, "", "", true, 403)
	send(path, body, "text/plain", write, "", false, 415)
	send(path, `{"extra":true}`, media, write, "", false, 400)
	if repo.calls != 0 {
		t.Fatal("invalid request reached storage")
	}
	if got := send(path, body, media, "", origin, true, 200); got != `{"outcome":"not_admitted"}` {
		t.Fatal(got)
	}
	publicOrigin = ""
	send(path, body, media, "", "", true, 200)
	publicOrigin = origin
	send(path, body, media, write, "https://untrusted.example", false, 200)
	resolve := func(input string, status int) string {
		t.Helper()
		return send(path, input, media, write, "", false, status)
	}
	if got := resolve(body, 200); got != `{"outcome":"not_admitted"}` {
		t.Fatal(got)
	}
	changed := strings.ReplaceAll(body, "private-release", "another")
	if got := resolve(changed, 400); strings.Contains(got, `"session"`) {
		t.Fatal(got)
	}
	if got := send("/v1/sessions", body, media, write, "", false, 409); !strings.Contains(got, `"code":"creation_not_admitted"`) || strings.Contains(got, `"session"`) {
		t.Fatal(got)
	}
	repo.err = errors.New("private write failure")
	resolve(body, 503)
	send("/v1/sessions", body, media, write, "", false, 503)
	repo.err = nil
	now := time.Now().UTC()
	lifecycle := session.NewLifecycle("existing-session", now)
	lifecycle.Provision.Step, lifecycle.Provision.FailedStep = session.StepFailed, session.StepEnsureWorkspace
	lifecycle.Provision.ResourcesMayExist = true
	repo.accepted = &session.Record{
		OwnerID: "owner", ID: "existing-session", RequestFingerprint: repo.marker.RequestFingerprint,
		Status: session.StateFailed, Failure: "workspace creation failed", CleanupPending: true,
		Capabilities: []string{}, Lifecycle: lifecycle, CreatedAt: now, UpdatedAt: now,
	}
	got := resolve(body, 200)
	var result struct {
		Outcome string         `json:"outcome"`
		Session session.Record `json:"session"`
	}
	if err := json.Unmarshal([]byte(got), &result); err != nil || result.Outcome != "accepted" || result.Session.ID != repo.accepted.ID ||
		result.Session.Status != session.StateFailed || !result.Session.CleanupPending || result.Session.Capabilities == nil {
		t.Fatal("missing failed session or pending cleanup", got, err)
	}
	if got := resolve(changed, 400); strings.Contains(got, "existing-session") {
		t.Fatal("mismatch exposed identity")
	}
	repo.accepted.ID = ""
	resolve(body, 503)
	for _, secret := range []string{"private-release", "private-creation-key", "private write failure", repo.marker.RequestFingerprint} {
		if strings.Contains(output.String(), secret) {
			t.Fatal("operation details in log")
		}
	}
}
