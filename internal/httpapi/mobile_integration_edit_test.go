package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const integrationsPath = "/api/v1/integrations"

// sharedLog takes the lines of a request and of the stream behind it.
type sharedLog struct {
	mu    sync.Mutex
	lines bytes.Buffer
}

func (l *sharedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines.Write(p)
}

// take returns the lines since the last call.
func (l *sharedLog) take() *bytes.Buffer {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := bytes.NewBufferString(l.lines.String())
	l.lines.Reset()
	return taken
}

// failingCredentials is a store whose writes can fail.
type failingCredentials struct {
	*credentialRecords
	err error
}

func (r *failingCredentials) UpsertCredential(ctx context.Context, record credentials.Record) error {
	if r.err != nil {
		return r.err
	}
	return r.credentialRecords.UpsertCredential(ctx, record)
}

func (r *failingCredentials) InsertCredential(ctx context.Context, record credentials.Record) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	return r.credentialRecords.InsertCredential(ctx, record)
}

func (r *failingCredentials) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	return r.credentialRecords.ReplaceCredentialVersion(ctx, record, previous)
}

// claudeDelivery takes Claude's token instead of a helper container.
type claudeDelivery struct {
	unusedAgentRuntime
	token string
	err   error
}

func (d *claudeDelivery) PublishClaudeAuth(_ context.Context, _, _ string, _ int64, token []byte, _ appRuntime.ClaudeContextSettings) error {
	if d.err == nil {
		d.token = string(token)
	}
	return d.err
}

type noSavedToken struct{}

func (noSavedToken) GitHubToken(context.Context, string) (string, error) {
	return "", errors.New("not used")
}
func (noSavedToken) GitLabToken(context.Context, string) (string, error) {
	return "", errors.New("not used")
}

type providerAnswer func(*http.Request) (*http.Response, error)

func (answer providerAnswer) RoundTrip(r *http.Request) (*http.Response, error) { return answer(r) }

type liveIntegrations struct {
	*mobileWorkspaceSource
	workspace.IntegrationSource
}

type integrationEditFixture struct {
	*mobileHTTPFixture
	token   string
	store   *failingCredentials
	claude  *claudeDelivery
	icons   *iconFixture
	phone   *workspace.Subscription
	logs    sharedLog
	seen    bytes.Buffer // every answer and frame a device received
	service *integrations.Service
	// provider answers for GitHub and GitLab; their real clients ask it.
	provider providerAnswer
}

// newIntegrationEditFixture runs inside a synctest bubble.
func newIntegrationEditFixture(t *testing.T) *integrationEditFixture {
	t.Helper()
	e := &integrationEditFixture{store: &failingCredentials{credentialRecords: &credentialRecords{records: map[string]credentials.Record{}}},
		claude: &claudeDelivery{}, icons: &iconFixture{values: map[string]integrationicons.Image{}}}
	logger := slog.New(slog.NewJSONHandler(&e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(e.store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	gitHub, err := github.NewClient(noSavedToken{})
	if err != nil {
		t.Fatal(err)
	}
	gitLab, err := gitlab.NewClient("https://gitlab.example", noSavedToken{})
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	http.DefaultTransport = providerAnswer(func(r *http.Request) (*http.Response, error) { return e.provider(r) })
	t.Cleanup(func() { http.DefaultTransport = transport })
	var manager *workspace.Manager
	e.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		e.service, err = integrations.NewServiceWithCatalog(t.Context(), t.Context(), vault, gitLab, cfg.Auth, e.claude, unusedCodexCatalog{}, logger)
		if err != nil {
			t.Fatal(err)
		}
		e.service.SetGitHub(gitHub)
		e.service.ConfigureClaude("base", nil)
		source := liveIntegrations{&mobileWorkspaceSource{}, workspace.ServiceSource{Integrations: e.service}}
		settings := workspace.DefaultConfig()
		settings.RefreshEvery, settings.ActivityEvery, settings.HeartbeatEvery = time.Hour, time.Hour, time.Hour
		if manager, err = workspace.NewManager(t.Context(), source, settings); err != nil {
			t.Fatal(err)
		}
		vault.SetChangeNotifier(manager.InvalidateIntegrations)
		e.service.SetChangeNotifier(manager.InvalidateIntegrations)
		cfg.Integrations, cfg.Workspace, cfg.Logger = e.service, manager, logger
		cfg.IntegrationIcons = integrationicons.New(e.icons, nil, auth.OwnerID)
	})
	t.Cleanup(manager.Close)
	e.token = e.signIn()
	if e.phone, err = manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(e.token)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.phone.Close)
	e.heard()
	return e
}

func editRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func (e *integrationEditFixture) send(request *http.Request) *httptest.ResponseRecorder {
	result := e.serve(withBearer(request, e.token))
	fmt.Fprintf(&e.seen, "%d %v %s\n", result.Code, result.Header(), result.Body)
	return result
}

// heard names the settings and connection events since the last call.
func (e *integrationEditFixture) heard() []string {
	time.Sleep(time.Second)
	synctest.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	names := map[string]bool{}
	for {
		frame, err := e.phone.NextFrame(ctx)
		if err != nil {
			return slices.Sorted(maps.Keys(names))
		}
		e.seen.Write(frame.Payload)
		var got deviceFrame
		if json.Unmarshal(frame.Payload, &got) == nil && got.Type == "resource.upsert" && (got.Kind == "settings" || got.Kind == "agent_connection") {
			names[got.Kind+":"+got.ID] = true
		}
	}
}

func provided(status int, body string) providerAnswer {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Request: r, Body: io.NopCloser(strings.NewReader(body)),
			Header: http.Header{"X-Oauth-Scopes": {"repo"}, "Content-Type": {"application/json"}}}, nil
	}
}

const acceptedToken = `{"login":"octo","active":true,"scopes":["api"]}`

// A device saves the three tokens and Claude's context and disconnects every
// integration, on the routes and with the answers of the browser.
func TestMobileIntegrationEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newIntegrationEditFixture(t)
		e.provider = provided(http.StatusOK, acceptedToken)
		if _, err := e.service.ConnectGitHub(t.Context(), auth.OwnerID, "ghp_first"); err != nil {
			t.Fatal(err)
		}
		e.heard()
		const claude = "agent_connection:claude"
		for _, step := range []struct {
			target, body string
			status       int
			answer       string
			resource     string
			heard        []string
		}{
			// A valid token replaced by another shows nothing new on the page.
			{"PUT /github", `{"token":"ghp_x"}`, http.StatusOK, `{"connected":true,"token_type":"classic"}`, "", nil},
			{"PUT /gitlab", `{"token":"glpat-x"}`, http.StatusOK, `{"connected":true}`, "", []string{"settings:integrations"}},
			{"PUT /claude", `{"token":"claude-x"}`, http.StatusAccepted, `{"saved":true}`, "", []string{claude, "settings:integrations"}},
			{"PUT /claude/context", `{"auto_compact":true,"threshold":500000,"percentage_base":"window"}`, http.StatusNoContent, "", "", []string{"settings:integrations"}},
			{"DELETE /github", "", http.StatusNoContent, "", "github", []string{"settings:integrations"}},
			{"DELETE /github", "", http.StatusNoContent, "", "github", nil},
			{"DELETE /gitlab", "", http.StatusNoContent, "", "gitlab", []string{"settings:integrations"}},
			{"DELETE /claude", "", http.StatusNoContent, "", "claude", []string{claude, "settings:integrations"}},
			{"DELETE /openai", "", http.StatusNoContent, "", "openai", nil},
			{"DELETE /codex", "", http.StatusNoContent, "", "codex", nil},
		} {
			method, path, _ := strings.Cut(step.target, " ")
			e.logs.take()
			result := e.send(editRequest(method, integrationsPath+path, step.body))
			if result.Code != step.status || strings.TrimSpace(result.Body.String()) != step.answer || result.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s = %d %s", step.target, result.Code, result.Body)
			}
			pattern := method + " " + integrationsPath + path
			if step.resource != "" {
				pattern = "DELETE " + integrationsPath + "/{kind}"
			}
			lines := changes(t, e.logs.take())
			if len(lines) != 1 || lines[0]["action"] != pattern || lines[0]["resource_type"] != "integrations" ||
				lines[0]["resource_id"] != step.resource || lines[0]["device_id"] != deviceID(e.token) || lines[0]["outcome"] != nil {
				t.Fatalf("%s left %v", step.target, lines)
			}
			if got := e.heard(); !slices.Equal(got, step.heard) {
				t.Fatalf("%s sent %q, want %q", step.target, got, step.heard)
			}
		}
		if e.claude.token != "" {
			t.Fatal("the disconnect of Claude was not delivered")
		}

		// The first is saved and only not delivered; the second may be saved.
		for _, failure := range []struct {
			target, body, code string
			delivery, store    error
		}{
			{"PUT /claude/context", `{"auto_compact":true,"threshold":600000,"percentage_base":"window"}`, "delivery_pending", errors.New("no helper"), nil},
			{"PUT /claude", `{"token":"claude-y"}`, "dependency_unavailable", nil, &writeoutcome.UnconfirmedError{Err: errors.New("the answer was lost")}},
		} {
			method, path, _ := strings.Cut(failure.target, " ")
			e.claude.err, e.store.err = failure.delivery, failure.store
			e.logs.take()
			wantError(t, e.send(editRequest(method, integrationsPath+path, failure.body)), http.StatusServiceUnavailable, failure.code)
			lines := changes(t, e.logs.take())
			if len(lines) != 1 || lines[0]["action"] != method+" "+integrationsPath+path || lines[0]["device_id"] != deviceID(e.token) || lines[0]["outcome"] != "unconfirmed" {
				t.Fatalf("%s, %s left %v", failure.target, failure.code, lines)
			}
			e.heard()
		}
		e.claude.err, e.store.err = nil, nil
		writes := e.store.writes
		e.logs.take()
		for _, refused := range []struct{ target, body, code string }{
			{"PUT /claude", `{"token":"two words"}`, "invalid_claude_token"},
			{"PUT /claude", `{"token":"x","extra":1}`, "invalid_json"},
			{"PUT /claude/context", `{"auto_compact":true,"threshold":1,"percentage_base":"window"}`, "invalid_claude_context"},
			{"PUT /github", `{"token":""}`, "invalid_github_token"},
			{"PUT /gitlab", `{"token":""}`, "invalid_gitlab_token"},
			{"DELETE /unknown", "", "invalid_request"},
			// Without the bots their own routes are missing; this one knows no bot.
			{"DELETE /mattermost", "", "invalid_request"},
			{"DELETE /telegram", "", "invalid_request"},
		} {
			method, path, _ := strings.Cut(refused.target, " ")
			wantError(t, e.send(editRequest(method, integrationsPath+path, refused.body)), http.StatusBadRequest, refused.code)
		}
		if got := e.heard(); len(got) != 0 || e.store.writes != writes || len(changes(t, e.logs.take())) != 0 {
			t.Fatalf("refusals sent %q and made %d writes", got, e.store.writes-writes)
		}
	})
}

// A token sent from a device appears in no log, answer, event or stored
// record, whatever happens to it.
func TestMobileTokensStayPrivate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newIntegrationEditFixture(t)
		echo := `{"message":"bad ` + mobileSecret + `","login":"` + mobileSecret + `"}`
		tokens := map[string]string{"github": "ghp_" + mobileSecret, "gitlab": "glpat-" + mobileSecret, "claude": mobileSecret}
		for _, path := range []struct {
			name     string
			provider providerAnswer
			store    error
			delivery error
			status   map[string]int
		}{
			{name: "accepted", provider: provided(http.StatusOK, acceptedToken), status: map[string]int{"github": 200, "gitlab": 200, "claude": 202}},
			{name: "provider refuses", provider: provided(http.StatusUnauthorized, echo), status: map[string]int{"github": 400, "gitlab": 400}},
			{name: "provider fails", provider: provided(http.StatusInternalServerError, echo), status: map[string]int{"github": 400, "gitlab": 400}},
			{name: "connection breaks", provider: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("write " + mobileSecret)
			}, status: map[string]int{"github": 400, "gitlab": 400}},
			{name: "store fails", provider: provided(http.StatusOK, acceptedToken), store: errors.New("write " + mobileSecret),
				status: map[string]int{"github": 503, "gitlab": 503, "claude": 503}},
			{name: "delivery fails", provider: provided(http.StatusOK, acceptedToken), delivery: errors.New("stdin " + mobileSecret),
				status: map[string]int{"claude": 202}},
		} {
			asked := false
			e.provider = func(r *http.Request) (*http.Response, error) {
				asked = true
				if value := r.Header.Get("Authorization") + r.Header.Get("PRIVATE-TOKEN"); !strings.Contains(value, mobileSecret) {
					t.Errorf("%s: the provider did not get the token", path.name)
				}
				return path.provider(r)
			}
			e.store.err, e.claude.err = path.store, path.delivery
			for kind, status := range path.status {
				asked = false
				result := e.send(editRequest(http.MethodPut, integrationsPath+"/"+kind, `{"token":"`+tokens[kind]+`"}`))
				if result.Code != status || asked != (kind != "claude") {
					t.Fatalf("%s, %s = %d %s, provider asked = %t", path.name, kind, result.Code, result.Body, asked)
				}
				e.heard()
			}
			e.send(httptest.NewRequest(http.MethodGet, integrationsPath, nil))
		}
		e.store.err = nil
		// The decoder's message must not repeat the body either.
		wantError(t, e.send(editRequest(http.MethodPut, integrationsPath+"/github", `{"token":"`+mobileSecret+`","`+mobileSecret+`":1}`)), http.StatusBadRequest, "invalid_json")
		wantError(t, e.send(editRequest(http.MethodPut, integrationsPath+"/github", `{"token":"`+mobileSecret)), http.StatusBadRequest, "invalid_json")

		logs := e.logs.take().String()
		if !strings.Contains(logs, `"event":"mobile_change"`) ||
			!strings.Contains(logs, `"outcome":"failed"`) || !strings.Contains(e.seen.String(), `"agent_connection"`) {
			t.Fatal("the test saw too little")
		}
		for name, text := range map[string]string{"logs": logs, "answers and frames": e.seen.String()} {
			if at := strings.Index(text, mobileSecret); at >= 0 {
				t.Errorf("the token is in the %s: %s", name, text[max(0, at-300):at+len(mobileSecret)])
			}
		}
		for id, record := range e.store.records {
			if encoded, _ := json.Marshal(record); bytes.Contains(encoded, []byte(mobileSecret)) || bytes.Contains(record.Ciphertext, []byte(mobileSecret)) {
				t.Errorf("%s is stored in the open", id)
			}
		}
	})
}

// A device revoked while its request runs changes nothing: after the body,
// after the provider's check, after a read and right after its sign-in. When
// the check itself fails, nothing is written either.
func TestMobileIntegrationEditOfARevokedDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newIntegrationEditFixture(t)
		accept := provided(http.StatusOK, acceptedToken)
		e.provider = accept
		for _, kind := range []string{"github", "gitlab", "claude"} {
			if result := e.send(editRequest(http.MethodPut, integrationsPath+"/"+kind, `{"token":"ghp_old"}`)); result.Code >= 300 {
				t.Fatalf("%s = %d %s", kind, result.Code, result.Body)
			}
		}
		e.heard()

		var end func()
		once := func() {
			if hook := end; hook != nil {
				end = nil
				hook()
			}
		}
		afterSignIn := func(*http.Request) { e.mobileHTTPFixture.store.onTouch = func(context.Context) { once() } }
		afterBody := func(r *http.Request) { r.Body = io.NopCloser(&endedBody{r.Body, once}) }
		afterProvider := func(*http.Request) {
			e.provider = func(r *http.Request) (*http.Response, error) { once(); return accept(r) }
		}
		afterRead := func(*http.Request) { e.store.onRead = once }
		type moment struct {
			name string
			set  func(*http.Request)
		}
		signIn, body, provider, read := moment{"sign-in", afterSignIn}, moment{"body", afterBody}, moment{"provider", afterProvider}, moment{"read", afterRead}
		const contextBody = `{"auto_compact":false,"threshold":100000,"percentage_base":"window"}`
		for _, row := range []struct {
			target, body string
			moments      []moment
		}{
			{"PUT " + integrationsPath + "/github", `{"token":"ghp_new"}`, []moment{signIn, body, provider}},
			{"PUT " + integrationsPath + "/gitlab", `{"token":"new"}`, []moment{signIn, body, provider}},
			{"PUT " + integrationsPath + "/claude", `{"token":"new"}`, []moment{signIn, body, read}},
			{"PUT " + integrationsPath + "/claude/context", contextBody, []moment{signIn, body, read}},
			{"DELETE " + integrationsPath + "/github", "", []moment{signIn}},
			{"DELETE " + integrationsPath + "/gitlab", "", []moment{signIn}},
			{"DELETE " + integrationsPath + "/openai", "", []moment{signIn}},
			{"DELETE " + integrationsPath + "/claude", "", []moment{signIn, read}},
			{"DELETE " + integrationsPath + "/codex", "", []moment{signIn}},
			{"PUT " + integrationIconsPath + "/github", string(syntheticIcon(t, 9)), []moment{signIn, body}},
			{"DELETE " + integrationIconsPath + "/github", "", []moment{signIn}},
		} {
			method, path, _ := strings.Cut(row.target, " ")
			for _, moment := range row.moments {
				for _, unavailable := range []bool{false, true} {
					name := fmt.Sprintf("%s, %s, check fails = %t", row.target, moment.name, unavailable)
					e.token = e.signIn()
					saved, icons := maps.Clone(e.store.records), len(e.icons.values)
					writes := e.store.writes
					e.logs.take()
					end = func() {
						if unavailable {
							e.mobileHTTPFixture.store.mu.Lock()
							e.mobileHTTPFixture.store.deviceReadErr = errors.New("the store is down")
							e.mobileHTTPFixture.store.mu.Unlock()
							return
						}
						if err := e.mobileHTTPFixture.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(e.token)); err != nil {
							t.Error(err)
						}
					}
					request := editRequest(method, path, row.body)
					moment.set(request)
					result := e.send(request)
					e.mobileHTTPFixture.store.deviceReadErr, e.provider = nil, accept
					if end != nil {
						t.Fatalf("%s: the moment never came: %d %s", name, result.Code, result.Body)
					}
					if unavailable {
						if result.Code != http.StatusServiceUnavailable || strings.Contains(result.Body.String(), "Could not confirm") {
							t.Fatalf("%s = %d %s", name, result.Code, result.Body)
						}
					} else {
						wantMobile401(t, result, "revoked")
					}
					if e.store.writes != writes || !maps.EqualFunc(saved, e.store.records, func(a, b credentials.Record) bool { return bytes.Equal(a.Ciphertext, b.Ciphertext) }) || len(e.icons.values) != icons {
						t.Fatalf("%s wrote", name)
					}
					// A failed check is a 503 like any other: its line claims no
					// saved change.
					lines := changes(t, e.logs.take())
					if unavailable && (len(lines) != 1 || lines[0]["outcome"] != "unconfirmed") || !unavailable && len(lines) != 0 {
						t.Fatalf("%s left %v", name, lines)
					}
				}
			}
		}
		if got := e.heard(); len(got) != 0 {
			t.Fatalf("revoked devices sent %q", got)
		}
	})
}

// lossyIcons saves an icon and loses the answer, or never tries.
type lossyIcons struct {
	*iconFixture
	err error
}

func (s *lossyIcons) SaveIntegrationIcon(ctx context.Context, owner, service string, icon integrationicons.Image) error {
	return errors.Join(s.iconFixture.SaveIntegrationIcon(ctx, owner, service, icon), s.err)
}

func (s *lossyIcons) ResetIntegrationIcon(ctx context.Context, owner, service string) error {
	return errors.Join(s.iconFixture.ResetIntegrationIcon(ctx, owner, service), s.err)
}

// A device changes the icons, the owner's avatar among them, within the
// browser's limits.
func TestMobileIntegrationIconEdit(t *testing.T) {
	store := &lossyIcons{iconFixture: &iconFixture{values: map[string]integrationicons.Image{}}}
	var logs bytes.Buffer
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.IntegrationIcons = integrationicons.New(store, nil, auth.OwnerID)
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	})
	heard := 0
	api := integrationIconAPI{icons: integrationicons.New(store, nil, auth.OwnerID), uploads: make(chan struct{}, 1), changed: func(string) { heard++ }}
	token := f.signIn()
	put := func(service string, raw []byte) *http.Request {
		return httptest.NewRequest(http.MethodPut, integrationIconsPath+"/"+service, bytes.NewReader(raw))
	}
	reset := func(service string) *http.Request {
		return httptest.NewRequest(http.MethodDelete, integrationIconsPath+"/"+service, nil)
	}
	for _, service := range integrationicons.Slots() {
		for _, request := range []*http.Request{put(service, syntheticIcon(t, 7)), reset(service)} {
			logs.Reset()
			result := f.serve(withBearer(request, token))
			var icon integrationIconMetadata
			if err := json.Unmarshal(result.Body.Bytes(), &icon); err != nil || result.Code != http.StatusOK || icon.Service != service || icon.Custom != (request.Method == http.MethodPut) {
				t.Fatalf("%s %s = %d %s", request.Method, service, result.Code, result.Body)
			}
			if _, saved := store.values[service]; saved != icon.Custom {
				t.Fatalf("%s %s: saved = %t", request.Method, service, saved)
			}
			lines := changes(t, &logs)
			if len(lines) != 1 || lines[0]["action"] != request.Method+" "+integrationIconsPath+"/{service}" || lines[0]["resource_type"] != "settings" || lines[0]["resource_id"] != service {
				t.Fatalf("%s %s left %v", request.Method, service, lines)
			}
		}
	}
	logs.Reset()
	wantError(t, f.serve(withBearer(put("github", bytes.Repeat([]byte("x"), integrationicons.MaxInput+1)), token)), http.StatusRequestEntityTooLarge, "icon_too_large")
	unsized := put("github", bytes.Repeat([]byte("x"), integrationicons.MaxInput+1))
	unsized.ContentLength = -1
	wantError(t, f.serve(withBearer(unsized, token)), http.StatusRequestEntityTooLarge, "icon_too_large")
	wantError(t, f.serve(withBearer(put("github", []byte("not an image")), token)), http.StatusUnsupportedMediaType, "icon_format")
	wantError(t, f.serve(withBearer(put("telegram", syntheticIcon(t, 7)), token)), http.StatusNotFound, "not_found")
	wantError(t, f.serve(withBearer(reset("telegram"), token)), http.StatusNotFound, "not_found")
	if len(store.values) != 0 || len(changes(t, &logs)) != 0 {
		t.Fatalf("a refused icon was saved: %d", len(store.values))
	}

	// An icon that may have been saved is told of, a proven failure is not.
	for _, test := range []struct {
		err   error
		heard int
	}{{nil, 1}, {&writeoutcome.UnconfirmedError{Err: errors.New("the answer was lost")}, 1}, {errors.New("the store is closed to writes"), 0}} {
		store.err = test.err
		for _, call := range []struct {
			request *http.Request
			serve   sessionHandler
		}{{put("github", syntheticIcon(t, 7)), api.upload}, {reset("github"), api.reset}} {
			heard = 0
			call.request.SetPathValue("service", "github")
			result := httptest.NewRecorder()
			call.serve(result, call.request, auth.OwnerID)
			want := http.StatusOK
			if test.err != nil {
				want = http.StatusServiceUnavailable
			}
			if result.Code != want || heard != test.heard {
				t.Fatalf("%v, %s = %d, heard %d times", test.err, call.request.Method, result.Code, heard)
			}
		}
	}
}

// What stays in the browser: the OpenAI key, the Codex sign-in and the bots.
func TestMobileIntegrationEditLeavesTheRestClosed(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	_, full, err := newRouter(fullHandlerConfig(t, f.service))
	if err != nil {
		t.Fatal(err)
	}
	gate := mobileGate{service: f.service, mux: full.mux, available: true, next: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s reached a handler", r.Method, r.URL.Path)
	})}
	token := f.signIn()
	for _, target := range []string{"PUT /openai", "POST /codex/login", "GET /codex/login/current", "GET /codex/login/1", "DELETE /codex/login/1",
		"GET /mattermost", "PUT /mattermost", "DELETE /mattermost", "PATCH /mattermost/presentation", "POST /mattermost/binding-code",
		"GET /telegram", "PUT /telegram", "DELETE /telegram", "PATCH /telegram/presentation", "POST /telegram/binding-code", "POST /telegram/retry"} {
		method, path, _ := strings.Cut(target, " ")
		result := httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(editRequest(method, integrationsPath+path, "{}"), token))
		wantError(t, result, http.StatusForbidden, "mobile_route_forbidden")
	}
}
