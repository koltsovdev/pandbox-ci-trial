package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func decodedGzip(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("invalid gzip headers %v for %d bytes", rec.Header(), rec.Body.Len())
	}
	reader, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSPARepresentations(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "assets"), 0755); err != nil {
		t.Fatal(err)
	}
	const immutable = "public, max-age=31536000, immutable"
	files := []struct{ name, body, cache string }{
		{"assets/index-D3k_u-Yz.js", strings.Repeat("console.log('hello');\n", 200), immutable},
		{"assets/index-bR31dk_0.css", strings.Repeat("body { color: green; }\n", 100), immutable},
		{"index.html", "<!doctype html><div>home</div>", "no-cache"},
		{"assets/icon.svg", "<svg></svg>", ""},
		{"data.json", `{"enabled":true}`, ""},
		{"assets/app.js", "alert(1)", ""},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"assets/photo.png", "assets/audio.mp3"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("x", 2048)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	handler := spaHandler(dir)
	request := func(method, name, encoding string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/"+name, nil)
		req.Header.Set("Accept-Encoding", encoding)
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		counted := &trafficResponse{ResponseWriter: rec}
		handler.ServeHTTP(counted, req)
		if counted.bytes != int64(rec.Body.Len()) {
			t.Fatalf("traffic bytes = %d, sent %d", counted.bytes, rec.Body.Len())
		}
		return rec
	}
	for _, name := range []string{"assets/photo.png", "assets/audio.mp3"} {
		rec := request("GET", name, "gzip")
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Body.Len() != 2048 {
			t.Fatalf("media %s = %d %v", name, rec.Code, rec.Header())
		}
	}
	for _, f := range files {
		t.Run(f.name, func(t *testing.T) {
			plain := request("GET", f.name, "")
			zipped := request("GET", f.name, "br, GZip;q=0.7")
			for _, rec := range []*httptest.ResponseRecorder{plain, zipped} {
				if rec.Code != 200 || rec.Header().Get("Cache-Control") != f.cache || rec.Header().Get("Vary") != "Accept-Encoding" {
					t.Fatalf("got %d %v", rec.Code, rec.Header())
				}
			}
			if plain.Header().Get("Content-Encoding") != "" || plain.Body.String() != f.body || plain.Header().Get("Content-Type") != zipped.Header().Get("Content-Type") {
				t.Fatalf("incorrect identity response or media type: %v %v", plain.Header(), zipped.Header())
			}
			head := request("HEAD", f.name, "gzip")
			if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" || head.Header().Get("Content-Length") != strconv.Itoa(zipped.Body.Len()) {
				t.Fatalf("HEAD = %d %v, %d bytes", head.Code, head.Header(), head.Body.Len())
			}
			if f.name != "index.html" {
				conditional := request("GET", f.name, "gzip", "If-Modified-Since", plain.Header().Get("Last-Modified"))
				if conditional.Code != 304 || conditional.Body.Len() != 0 || conditional.Header().Get("Content-Length") != "" || conditional.Header().Get("Vary") != "Accept-Encoding" {
					t.Fatalf("conditional = %d %v", conditional.Code, conditional.Header())
				}
			}
			t.Logf("%d bytes -> %d bytes", plain.Body.Len(), zipped.Body.Len())
			if decodedGzip(t, zipped) != f.body {
				t.Fatal("gzip payload differs")
			}
		})
	}
	future := time.Now().UTC().Add(24 * time.Hour).Format(http.TimeFormat)
	for _, name := range []string{"", "index.html", "settings/integrations"} {
		for _, encoding := range []string{"", "gzip"} {
			rec := request("GET", name, encoding, "If-Modified-Since", future)
			if rec.Code != http.StatusOK || rec.Header().Get("Last-Modified") != "" || rec.Header().Get("Cache-Control") != "no-cache" {
				t.Fatalf("conditional index at %q = %d %v", name, rec.Code, rec.Header())
			}
			body := rec.Body.String()
			if encoding == "gzip" {
				body = decodedGzip(t, rec)
			}
			if body != files[2].body {
				t.Fatalf("wrong index at %q with encoding %q", name, encoding)
			}
		}
	}
	for _, name := range []string{"assets/", "assets/missing-12345678.js", "assets/missing.css"} {
		rec := request("GET", name, "gzip")
		if rec.Code != 404 || rec.Header().Get("Cache-Control") != "" || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("missing asset %q = %d %v", name, rec.Code, rec.Header())
		}
	}
	for _, encoding := range []string{"", "gzip"} {
		full := request("GET", files[0].name, encoding)
		modified := full.Header().Get("Last-Modified")
		if modified == "" {
			t.Fatal("missing Last-Modified for script")
		}
		for _, ranges := range []string{"bytes=3-", "bytes=0-2,5-7"} {
			rec := request("GET", files[0].name, encoding, "Range", ranges, "If-Range", modified)
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Range") != "" ||
				rec.Header().Get("Content-Encoding") != encoding || !bytes.Equal(rec.Body.Bytes(), full.Body.Bytes()) {
				t.Fatalf("script range %q with encoding %q = %d %v, %d bytes", ranges, encoding, rec.Code, rec.Header(), rec.Body.Len())
			}
		}
	}
	part := request("GET", "assets/audio.mp3", "gzip", "Range", "bytes=0-2")
	if part.Code != http.StatusPartialContent || part.Body.String() != "xxx" || part.Header().Get("Content-Encoding") != "" {
		t.Fatalf("audio range = %d %v", part.Code, part.Header())
	}
}

// testdata/page-viewer-headers.json is what the browser tests serve the frame
// with, so it must stay exactly what the server sends.
func TestPageViewer(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/page-viewer-headers.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile("../../web/public/page-viewer.html")
	if err != nil {
		t.Fatal(err)
	}
	get := func(webDir, target, encoding string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		handler, err := NewHandler(readyHandlerConfig(NewReadiness(), webDir))
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Accept-Encoding", encoding)
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	future := time.Now().UTC().Add(24 * time.Hour).Format(http.TimeFormat)
	for _, encoding := range []string{"", "gzip"} {
		for _, headers := range [][]string{nil, {"Range", "bytes=0-9"}, {"If-Modified-Since", future}} {
			rec := get("../../web/public", "/page-viewer.html", encoding, headers...)
			body := rec.Body.String()
			if encoding == "gzip" {
				body = decodedGzip(t, rec)
			}
			if rec.Code != http.StatusOK || body != string(page) || rec.Header().Get("Content-Encoding") != encoding {
				t.Fatalf("%q %v = %d %v", encoding, headers, rec.Code, rec.Header())
			}
			got := rec.Header().Clone()
			for _, name := range []string{"Accept-Ranges", "Content-Encoding", "Content-Length", "Vary", "X-Request-ID"} {
				got.Del(name)
			}
			for name, value := range want {
				if values := got.Values(name); !slices.Equal(values, []string{value}) {
					t.Errorf("%q %v: %s = %q, want %q", encoding, headers, name, values, value)
				}
				got.Del(name)
			}
			if len(got) != 0 {
				t.Errorf("%q %v: other headers %v", encoding, headers, got)
			}
		}
	}

	// Nothing else may answer in its place, and no other path loses its policy.
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "<!doctype html><div>home</div>")
	missing := get(dir, "/page-viewer.html", "gzip")
	write("page-viewer.html", "<!doctype html><script></script>")
	for name, rec := range map[string]*httptest.ResponseRecorder{"missing": missing, "without a policy": get(dir, "/page-viewer.html", "gzip")} {
		if rec.Code != http.StatusNotFound || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s = %d %v", name, rec.Code, rec.Header())
		}
	}
	for _, target := range []string{"/", "/index.html", "/workspace/page-viewer.html"} {
		rec := get(dir, target, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "home") || rec.Header().Get("X-Frame-Options") != "DENY" ||
			!strings.HasPrefix(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") || rec.Header().Get("Connection-Allowlist") != "" {
			t.Errorf("%s = %d %v", target, rec.Code, rec.Header())
		}
	}
}

func TestJSONTransfer(t *testing.T) {
	for _, tc := range []struct {
		name, method, encoding        string
		size, status                  int
		requestHeader, responseHeader string
		gzip                          bool
	}{
		{"threshold", "GET", "gzip", 1024, 200, "", "", true},
		{"small", "GET", "gzip", 1023, 200, "", "", false},
		{"identity", "GET", "", 2048, 200, "", "", false},
		{"disabled", "GET", "*;q=1, gzip;q=0", 2048, 200, "", "", false},
		{"unrelated", "GET", "xgzip, br", 2048, 200, "", "", false},
		{"head", "HEAD", "gzip", 1024, 200, "", "", true},
		{"head identity", "HEAD", "", 1024, 200, "", "", false},
		{"not modified", "GET", "gzip", 2048, 304, "", "", false},
		{"error", "GET", "gzip", 2048, 401, "", "", false},
		{"partial", "GET", "gzip", 2048, 206, "", "", false},
		{"range", "GET", "gzip", 2048, 200, "Range", "", false},
		{"websocket", "GET", "gzip", 2048, 200, "Upgrade", "", false},
		{"upgrade", "GET", "gzip", 2048, 200, "Connection", "", false},
		{"cookie", "GET", "gzip", 2048, 200, "", "Set-Cookie", false},
		{"encoded", "GET", "gzip", 2048, 200, "", "Content-Encoding", false},
		{"download", "GET", "gzip", 2048, 200, "", "Content-Disposition", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Repeat("x", tc.size-3)
			want := strconv.Quote(body) + "\n"
			registry := &routeRegistry{mux: http.NewServeMux()}
			registry.HandleFunc("GET /v1/questions", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Vary", "Origin")
				w.Header().Set("ETag", `"identity"`)
				w.Header().Set("Content-Length", strconv.Itoa(len(want)))
				if tc.responseHeader != "" {
					w.Header().Set(tc.responseHeader, "br")
				}
				writeJSON(w, tc.status, body)
			})
			req := httptest.NewRequest(tc.method, "/v1/questions", nil)
			req.Header.Set("Accept-Encoding", tc.encoding)
			if tc.requestHeader != "" {
				req.Header.Set(tc.requestHeader, map[string]string{"Range": "bytes=0-1", "Upgrade": "websocket", "Connection": "keep-alive, Upgrade"}[tc.requestHeader])
			}
			rec := httptest.NewRecorder()
			counted := &trafficResponse{ResponseWriter: rec}
			registry.mux.ServeHTTP(counted, req)
			h := rec.Result().Header
			if rec.Code != tc.status || counted.bytes != int64(rec.Body.Len()) {
				t.Fatalf("got %d, counted %d of %d bytes", rec.Code, counted.bytes, rec.Body.Len())
			}
			if (tc.status == 200 || tc.status == 304) && strings.Join(h.Values("Vary"), ",") != "Origin,Accept-Encoding" {
				t.Fatalf("Vary = %v", h.Values("Vary"))
			}
			if (h.Get("Content-Encoding") == "gzip") != tc.gzip || tc.responseHeader != "" && h.Get(tc.responseHeader) != "br" {
				t.Fatalf("unexpected headers %v", h)
			}
			if tc.status == 304 {
				if rec.Body.Len() != 0 || h.Get("Content-Length") != "" {
					t.Fatalf("304 with body or length: %v", h)
				}
				return
			}
			if tc.gzip && h.Get("ETag") != "" {
				t.Fatalf("strong identity validator on gzip: %v", h)
			}
			if tc.method == "HEAD" {
				get := httptest.NewRecorder()
				req.Method = "GET"
				registry.mux.ServeHTTP(get, req)
				if rec.Body.Len() != 0 || h.Get("Content-Length") != strconv.Itoa(get.Body.Len()) {
					t.Fatalf("HEAD = %v, GET sent %d", h, get.Body.Len())
				}
				return
			}
			got := rec.Body.String()
			if tc.gzip {
				t.Logf("%d bytes -> %d bytes", len(want), rec.Body.Len())
				got = decodedGzip(t, rec)
			}
			if got != want {
				t.Fatal("JSON body changed")
			}
		})
	}
}

func TestJSONTransferRoutes(t *testing.T) {
	for _, tc := range []struct {
		pattern  string
		compress bool
	}{
		{"GET /v1/sessions", true},
		{"GET /v1/sessions/{id}", true},
		{"GET /v1/sessions/{id}/conversations", true},
		{"GET /v1/conversations/{id}/history", true},
		{"GET /api/v1/auth/me", false},
		{"GET " + mobileDevicesPath, false},
		{"POST /api/v1/auth/login", false},
		{"POST /api/v1/auth/mfa/setup", false},
		{"GET /api/v1/service-tokens", false},
		{"POST /api/v1/service-tokens", false},
		{"GET /api/v1/integrations/codex/login/current", false},
		{"GET /v1/sessions/{id}/terminals", false},
		{"POST /v1/terminals/{id}/attachments", false},
		{"GET /v1/terminals/{id}/attach", false},
		{"GET /v1/sessions/{id}/files/{name}", false},
		{"GET /v1/conversations/{id}/history/{seq}/file", false},
		{"GET /v1/conversations/{id}/questions/{number}/images/{index}", false},
		{"POST " + voiceTranscriptPath, false},
		{mobileFeedPage, false}, {mobileFeedChanges, false}, {mobileFeedTool, false},
		{"GET /v1/unknown", false},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			registry := &routeRegistry{mux: http.NewServeMux()}
			registry.HandleFunc(tc.pattern, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, strings.Repeat("x", 2048))
			})
			method, path, _ := strings.Cut(tc.pattern, " ")
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			registry.mux.ServeHTTP(rec, req)
			if rec.Code != 200 || (rec.Header().Get("Content-Encoding") != "") != tc.compress {
				t.Fatalf("got %d %v", rec.Code, rec.Header())
			}
		})
	}
}

func TestTransferFlushIsImmediate(t *testing.T) {
	for _, path := range []string{"/v1/workspace/stream", "/v1/questions"} {
		registry := &routeRegistry{mux: http.NewServeMux()}
		rec := httptest.NewRecorder()
		registry.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			const event = "data: ready\n\n"
			_, _ = io.WriteString(w, event)
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Fatal(err)
			}
			if !rec.Flushed || rec.Body.String() != event || rec.Header().Get("Content-Encoding") != "" {
				t.Fatalf("%s first event was delayed or encoded", path)
			}
		})
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		registry.mux.ServeHTTP(&trafficResponse{ResponseWriter: rec}, req)
	}
}

func TestJSONTransferPreservesConnectionDiagnostics(t *testing.T) {
	registry := &routeRegistry{mux: http.NewServeMux()}
	registry.HandleFunc("GET /v1/questions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{"code": "forbidden"}})
	})
	req := httptest.NewRequest("GET", "/v1/questions", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	observer := &connectionResponse{ResponseWriter: &trafficResponse{ResponseWriter: rec}}
	registry.mux.ServeHTTP(observer, req)
	if observer.status != http.StatusForbidden || len(observer.attrs) == 0 || observer.attrs[0].Key != "error_code" {
		t.Fatalf("missing connection diagnostics: %d %v", observer.status, observer.attrs)
	}
}
