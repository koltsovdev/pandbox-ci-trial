package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type terminalControlStore struct {
	terminal.Repository
	mu  sync.Mutex
	tab terminal.Record
	err error
}

func (s *terminalControlStore) TerminalByID(context.Context, string) (terminal.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tab, s.err
}

type terminalControlSessionStore struct{ session.Repository }

func (*terminalControlSessionStore) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{ID: "session", OwnerID: "owner"}, nil
}

func TestGetTerminalDistinguishesNotFoundFromLookupFailure(t *testing.T) {
	sessions, err := session.NewService(&terminalControlSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		lookupErr  error
		wantStatus int
		wantCode   string
	}{
		{"missing tab", terminal.ErrNotFound, http.StatusNotFound, "not_found"},
		{"storage failure", context.DeadlineExceeded, http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &terminalControlStore{err: test.lookupErr}
			service, err := terminal.NewService(t.Context(), store, sessions, &openOutcomeRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown()
			request := httptest.NewRequest(http.MethodGet, "/v1/terminals/tab", nil)
			request.SetPathValue("id", "tab")
			recorder := httptest.NewRecorder()
			(terminalAPI{service: service}).get(recorder, request, "owner")
			var response struct {
				Error struct{ Code string } `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != test.wantStatus || response.Error.Code != test.wantCode {
				t.Fatalf("status = %d, code = %q; want %d, %q", recorder.Code, response.Error.Code, test.wantStatus, test.wantCode)
			}
		})
	}
}

type terminalControlTokenStore struct{ auth.Repository }

type loginTargetResolverFunc func(context.Context, string, string) (terminal.RuntimeTarget, error)

func (resolve loginTargetResolverFunc) ResolveLoginTerminalTarget(ctx context.Context, ownerID, generation string) (terminal.RuntimeTarget, error) {
	return resolve(ctx, ownerID, generation)
}

func (*terminalControlTokenStore) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{ID: "test-token", Scopes: []string{"terminals:write"}}, nil
}

func (*terminalControlTokenStore) TouchServiceToken(context.Context, string, time.Time) error {
	return nil
}

// terminalSnapshotRuntime delays one accepted attachment result after the
// service has sent the initial resume. This is the boundary at which an older
// HTTP continuation used to escape the per-Tab owner.
type terminalSnapshotRuntime struct {
	oldSnapshotRelease  chan struct{}
	oldHandlerContinued chan struct{}
	oldHandlerOnce      sync.Once
	takeovers           chan string
	closedBridges       atomic.Int64
}

func (r *terminalSnapshotRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &terminalSnapshotBridge{runtime: r, frames: make(chan []byte, 4), closed: make(chan struct{})}, nil
}

type terminalSnapshotBridge struct {
	runtime   *terminalSnapshotRuntime
	frames    chan []byte
	closed    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	clientID  string
	receives  int
}

func (b *terminalSnapshotBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Incarnation: "incarnation"}
}

func (b *terminalSnapshotBridge) Send(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-b.closed:
		return io.EOF
	default:
	}
	message := value.(map[string]any)
	switch message["type"] {
	case "terminal.attach":
		b.mu.Lock()
		b.clientID = message["client_id"].(string)
		b.mu.Unlock()
		frame, _ := json.Marshal(map[string]any{"type": "terminal.attach.result", "controller": false, "terminal": map[string]any{"id": "tab", "status": "running", "generation": 1, "controller_epoch": 1}})
		b.frames <- frame

	}
	return nil
}

func (b *terminalSnapshotBridge) Receive(ctx context.Context, target any) error {
	b.mu.Lock()
	old := b.clientID == "old-browser"
	b.receives++
	continued := b.receives > 1
	b.mu.Unlock()
	if old && continued {
		b.runtime.oldHandlerOnce.Do(func() { close(b.runtime.oldHandlerContinued) })
	}
	if old {
		select {
		case <-b.runtime.oldSnapshotRelease:
		case <-b.closed:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case frame := <-b.frames:
		return json.Unmarshal(frame, target)
	case <-b.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *terminalSnapshotBridge) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
		b.runtime.closedBridges.Add(1)
	})
	b.mu.Lock()
	old := b.clientID == "old-browser"
	b.mu.Unlock()
	if old {
		b.runtime.oldHandlerOnce.Do(func() { close(b.runtime.oldHandlerContinued) })
	}
	return nil
}

func TestTerminalPingPolicyBoundsEachProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Bound the client read independently in case attach loses its ping deadline.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		api, _ := newTerminalPingAPI(t, ctx)
		api.terminalPingInterval = 3 * time.Millisecond
		api.terminalPingTimeout = 7 * time.Millisecond
		var firstTick time.Time
		var pingErr error
		api.terminalPing = func(ctx context.Context, _ *websocket.Conn) error {
			firstTick = time.Now()
			<-ctx.Done()
			pingErr = context.Cause(ctx)
			return pingErr
		}
		interval, timeout, _ := api.pingPolicy()
		if interval != 3*time.Millisecond || timeout != 7*time.Millisecond {
			t.Fatalf("ping policy = %s/%s", interval, timeout)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/terminals/{id}/attach", api.attach)
		listener := newPipeListener()
		server := &http.Server{Handler: mux}
		go func() { _ = server.Serve(listener) }()
		defer server.Close()

		started := time.Now()
		conn, _, err := websocket.Dial(ctx, "ws://pandbox.invalid/v1/terminals/tab/attach?client_id=ping-browser&intent=resume&access=control", &websocket.DialOptions{
			HTTPClient:   &http.Client{Transport: &http.Transport{DialContext: listener.dial}},
			Subprotocols: []string{terminalSubprotocol},
			HTTPHeader:   http.Header{"Authorization": {"Bearer reviewer-test-token"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		for err == nil {
			_, _, err = conn.Read(ctx)
		}
		if ctx.Err() != nil {
			t.Fatal("terminal remained open after the ping deadline")
		}
		if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("terminal close: %v", err)
		}
		synctest.Wait()
		if elapsed := firstTick.Sub(started); elapsed != interval {
			t.Fatalf("first ping after %s, want %s", elapsed, interval)
		}
		if !errors.Is(pingErr, context.DeadlineExceeded) {
			t.Fatalf("ping error = %v, want deadline exceeded", pingErr)
		}
		if elapsed := time.Since(firstTick); elapsed != timeout {
			t.Fatalf("terminal closed %s after ping, want %s", elapsed, timeout)
		}
	})
}

type openOutcomeSessionStore struct{ session.Repository }

func (*openOutcomeSessionStore) SessionByID(context.Context, string) (session.Record, error) {
	profile := appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/usr/bin:/bin", Locale: "C.UTF-8"}
	return session.Record{ID: "session", OwnerID: "owner", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: false}, nil
}

type mutableOpenOutcomeSessionStore struct {
	session.Repository
	reachable bool
	profile   appRuntime.ProcessProfile
}

func (store *mutableOpenOutcomeSessionStore) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &store.profile, RuntimeReachable: store.reachable}, nil
}

type openOutcomeTerminalStore struct {
	terminal.Repository
	inserts  int
	existing *terminal.Record
}

func (store *openOutcomeTerminalStore) TerminalByOperation(context.Context, string, string) (terminal.Record, error) {
	if store.existing != nil {
		return *store.existing, nil
	}
	return terminal.Record{}, terminal.ErrNotFound
}

func (store *openOutcomeTerminalStore) InsertTerminal(_ context.Context, record terminal.Record) (bool, error) {
	store.inserts++
	copy := record
	store.existing = &copy
	return true, nil
}

type openOutcomeRuntime struct {
	appRuntime.AgentRuntime
	dispatches int
}

type openOutcomeIdentityRuntime struct {
	appRuntime.AgentRuntime
	identity appRuntime.AgentIdentity
}

func (runtime *openOutcomeIdentityRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &openOutcomeIdentityBridge{identity: runtime.identity}, nil
}

type openOutcomeIdentityBridge struct{ identity appRuntime.AgentIdentity }

func (bridge *openOutcomeIdentityBridge) Identity() appRuntime.AgentIdentity { return bridge.identity }
func (*openOutcomeIdentityBridge) Send(context.Context, any) error {
	return errors.New("unexpected terminal dispatch")
}
func (*openOutcomeIdentityBridge) Receive(context.Context, any) error {
	return errors.New("unexpected terminal response")
}
func (*openOutcomeIdentityBridge) Close() error { return nil }

type lateOpenOutcomeTerminalStore struct {
	terminal.Repository
	pending  *terminal.Record
	existing *terminal.Record
}

func (store *lateOpenOutcomeTerminalStore) TerminalByOperation(context.Context, string, string) (terminal.Record, error) {
	if store.existing == nil {
		return terminal.Record{}, terminal.ErrNotFound
	}
	return *store.existing, nil
}

func (store *lateOpenOutcomeTerminalStore) InsertTerminal(_ context.Context, record terminal.Record) (bool, error) {
	if store.pending == nil && store.existing == nil {
		copy := record
		store.pending = &copy
		return false, context.DeadlineExceeded
	}
	if store.existing == nil {
		copy := *store.pending
		store.existing = &copy
		store.pending = nil
	}
	return false, nil
}

func (runtime *openOutcomeRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	runtime.dispatches++
	return nil, errors.New("unexpected dispatch")
}

func TestTerminalOpenPreflightRejectionExposesOutcome(t *testing.T) {
	sessions, err := session.NewService(&openOutcomeSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	store := &openOutcomeTerminalStore{}
	runtime := &openOutcomeRuntime{}
	service, err := terminal.NewService(t.Context(), store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	api := terminalAPI{service: service}
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/session/terminals", strings.NewReader(`{"title":"Terminal","launch_kind":"terminal"}`))
	request.SetPathValue("id", "session")
	request.Header.Set("Idempotency-Key", "preflight-open")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	api.open(recorder, request, "owner")
	var response struct {
		Error struct {
			Code             string `json:"code"`
			OperationOutcome string `json:"operation_outcome"`
		} `json:"error"`
	}
	if err = json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusConflict ||
		response.Error.Code != "terminal_conflict" ||
		response.Error.OperationOutcome != appRuntime.AgentAcceptanceRejectedBeforeAcceptance ||
		store.inserts != 1 || runtime.dispatches != 0 {
		t.Fatalf("operation error = status %d response %+v inserts=%d dispatches=%d", recorder.Code, response, store.inserts, runtime.dispatches)
	}
}

func TestTerminalOpenDurableRejectionPreservesBusinessReason(t *testing.T) {
	tests := []struct {
		name, code, message, reason string
	}{
		{name: "Codex readiness", code: "codex_connection_required", message: "Codex connection is not ready", reason: "login_required"},
		{name: "runtime contract", code: "runtime_contract_mismatch", message: "The sandbox runtime does not match the current terminal contract"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sessions, err := session.NewService(&openOutcomeSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
			if err != nil {
				t.Fatal(err)
			}
			store := &openOutcomeTerminalStore{existing: &terminal.Record{
				ID: "rejection", OwnerID: "owner", SessionID: "session", OperationID: "durable-rejection", RequestFingerprint: "e3b68291c701292609f281c904d5d3b7c684b5969c6d60f5a44258f1e933510c",
				OpenOutcome: terminal.OpenOutcomeRejectedBeforeAcceptance, OpenErrorCode: test.code,
				OpenErrorMessage: test.message, OpenErrorReason: test.reason,
			}}
			service, err := terminal.NewService(t.Context(), store, sessions, &openOutcomeRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown()
			request := httptest.NewRequest(http.MethodPost, "/v1/sessions/session/terminals", strings.NewReader(`{"title":"Terminal","launch_kind":"terminal"}`))
			request.SetPathValue("id", "session")
			request.Header.Set("Idempotency-Key", "durable-rejection")
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			(terminalAPI{service: service}).open(recorder, request, "owner")
			var response struct {
				Error struct {
					Code             string `json:"code"`
					Message          string `json:"message"`
					Reason           string `json:"reason"`
					OperationOutcome string `json:"operation_outcome"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusConflict || response.Error.Code != test.code || response.Error.Message != test.message || response.Error.Reason != test.reason || response.Error.OperationOutcome != appRuntime.AgentAcceptanceRejectedBeforeAcceptance {
				t.Fatalf("response status=%d body=%+v", recorder.Code, response)
			}
		})
	}
}

func TestTerminalOpenDuplicateInsertReturnsLateDurableRejection(t *testing.T) {
	profile := appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
	sessionStore := &mutableOpenOutcomeSessionStore{profile: profile}
	sessions, err := session.NewService(sessionStore, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	runtime := &openOutcomeIdentityRuntime{identity: appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(),
		InstallationID: "installation", SessionID: "session", Role: appRuntime.RoleWorkspace, Incarnation: "incarnation",
		Capabilities: appRuntime.CurrentCapabilities(),
		VTProfile:    appRuntime.VTProfileV1, ProcessProfile: &profile,
	}}
	store := &lateOpenOutcomeTerminalStore{}
	service, err := terminal.NewService(t.Context(), store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	api := terminalAPI{service: service}

	open := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/sessions/session/terminals", strings.NewReader(`{"title":"Terminal","launch_kind":"terminal"}`))
		request.SetPathValue("id", "session")
		request.Header.Set("Idempotency-Key", "late-rejection")
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		api.open(recorder, request, "owner")
		return recorder
	}
	if first := open(); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("initial response = %d %s, want retryable 503", first.Code, first.Body.String())
	}
	sessionStore.reachable = true
	for attempt := 0; attempt < 2; attempt++ {
		response := open()
		var body struct {
			Terminal *terminal.Record `json:"terminal"`
			Error    struct {
				Code             string `json:"code"`
				OperationOutcome string `json:"operation_outcome"`
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusConflict || body.Terminal != nil || body.Error.Code != "terminal_conflict" || body.Error.OperationOutcome != appRuntime.AgentAcceptanceRejectedBeforeAcceptance {
			t.Fatalf("attempt %d response = %d %+v, want durable 409 without terminal", attempt+1, response.Code, body)
		}
	}
}

func TestTerminalOpenFingerprintConflictDoesNotClaimRejection(t *testing.T) {
	sessions, err := session.NewService(&openOutcomeSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	store := &openOutcomeTerminalStore{existing: &terminal.Record{RequestFingerprint: "different-fingerprint"}}
	runtime := &openOutcomeRuntime{}
	service, err := terminal.NewService(t.Context(), store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/session/terminals", strings.NewReader(`{"title":"Terminal","launch_kind":"terminal"}`))
	request.SetPathValue("id", "session")
	request.Header.Set("Idempotency-Key", "existing-operation")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	(terminalAPI{service: service}).open(recorder, request, "owner")
	var response struct {
		Error struct {
			Code             string `json:"code"`
			OperationOutcome string `json:"operation_outcome"`
		} `json:"error"`
	}
	if err = json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusConflict || response.Error.Code != "terminal_conflict" ||
		response.Error.OperationOutcome != "" || store.inserts != 0 || runtime.dispatches != 0 {
		t.Fatalf("fingerprint conflict = status %d response %+v inserts=%d dispatches=%d", recorder.Code, response, store.inserts, runtime.dispatches)
	}
}

func TestLoginTerminalRequiresCurrentBrowserAndLiveGeneration(t *testing.T) {
	ctx := t.Context()
	store := &terminalControlStore{tab: terminal.Record{
		ID: "login-terminal", OwnerID: "owner", SessionID: "login-session", Purpose: terminal.PurposeCodexLogin,
		TargetGeneration: "login-generation", State: terminal.StateRunning, Generation: 1, RuntimeIncarnation: "runtime-generation",
	}}
	sessions, err := session.NewService(&terminalControlSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := terminal.NewService(ctx, store, sessions, &terminalSnapshotRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	live := true
	service.SetLoginTargetResolver(loginTargetResolverFunc(func(_ context.Context, ownerID, generation string) (terminal.RuntimeTarget, error) {
		if !live || ownerID != "owner" || generation != "login-generation" {
			return terminal.RuntimeTarget{}, terminal.ErrNotFound
		}
		return terminal.RuntimeTarget{Sandbox: appRuntime.Sandbox{SessionID: "login-session", RuntimeIncarnation: "runtime-generation"}}, nil
	}))
	api := terminalAPI{service: service}
	browser := httptest.NewRequest(http.MethodGet, "/v1/terminals/login-terminal", nil)
	if !api.loginTerminalBrowserAuthorized(browser, "owner", "login-terminal") {
		t.Fatal("current browser was rejected")
	}
	token := httptest.NewRequest(http.MethodGet, "/v1/terminals/login-terminal", nil)
	token.Header.Set("Authorization", "Bearer service-token")
	if api.loginTerminalBrowserAuthorized(token, "owner", "login-terminal") {
		t.Fatal("service token was allowed to read a login terminal")
	}
	live = false
	if api.loginTerminalBrowserAuthorized(browser, "owner", "login-terminal") {
		t.Fatal("stale lifecycle generation was allowed to read a login terminal")
	}
	// Cancel revokes the terminal target, not the owner's browser session.
	// A reconnect racing Cancel must not trigger global logout.
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	authStore := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)}}
	authentication, err := auth.NewService(authStore)
	if err != nil {
		t.Fatal(err)
	}
	api.sessions = sessionAPI{service: sessions, auth: authAPI{service: authentication, publicOrigin: "https://pandbox.example"}}
	mux := http.NewServeMux()
	api.register(mux)
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/terminals/login-terminal", ""},
		{http.MethodPost, "/v1/terminals/login-terminal/attachments", `{"client_session_id":"browser","desired_access":"acquire_or_resume"}`},
		{http.MethodGet, "/v1/terminals/login-terminal/attach?client_id=browser&intent=resume&access=control", ""},
	} {
		for _, authenticated := range []bool{true, false} {
			r := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			r.Header.Set("Origin", "https://pandbox.example")
			r.Header.Set("Sec-WebSocket-Protocol", terminalSubprotocol)
			r.Header.Set("Content-Type", "application/json")
			expected := http.StatusUnauthorized
			if authenticated {
				r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
				expected = http.StatusForbidden
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != expected || (authenticated && !strings.Contains(w.Body.String(), `"terminal_forbidden"`)) {
				t.Fatalf("%s %s authenticated=%v: status=%d body=%s", route.method, route.path, authenticated, w.Code, w.Body.String())
			}
			if authenticated {
				if _, err := authentication.AuthenticatePrincipal(ctx, r); err != nil {
					t.Fatalf("terminal denial invalidated browser authority: %v", err)
				}
			}
		}
	}
}

func newTerminalPingAPI(t *testing.T, ctx context.Context) (terminalAPI, *terminalSnapshotRuntime) {
	t.Helper()
	store := &terminalControlStore{tab: terminal.Record{ID: "tab", OwnerID: "owner", SessionID: "session", State: terminal.StateRunning, Generation: 1, RuntimeIncarnation: "incarnation", ControllerEpoch: 1}}
	sessions, err := session.NewService(&terminalControlSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	runtime := &terminalSnapshotRuntime{oldSnapshotRelease: make(chan struct{}), oldHandlerContinued: make(chan struct{}), takeovers: make(chan string, 1)}
	service, err := terminal.NewService(ctx, store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Shutdown)
	authentication, err := auth.NewService(&terminalControlTokenStore{})
	if err != nil {
		t.Fatal(err)
	}
	return terminalAPI{service: service, sessions: sessionAPI{service: sessions, auth: authAPI{service: authentication}}}, runtime
}

func TestTerminalPingFailureClosesItsRuntimeBridge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	api, runtime := newTerminalPingAPI(t, ctx)
	api.terminalPingInterval = 5 * time.Millisecond
	api.terminalPingTimeout = 5 * time.Millisecond
	api.terminalPing = func(context.Context, *websocket.Conn) error {
		return errors.New("injected missing pong")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/terminals/{id}/attach", api.attach)
	server := httptest.NewServer(mux)
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/tab/attach?client_id=ping-browser&intent=resume&access=control"
	connection, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{terminalSubprotocol}, HTTPHeader: http.Header{"Authorization": []string{"Bearer reviewer-test-token"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.CloseNow()
	go func() {
		for {
			if _, _, readErr := connection.Read(ctx); readErr != nil {
				return
			}
		}
	}()
	for runtime.closedBridges.Load() == 0 {
		if err := ctx.Err(); err != nil {
			t.Fatal("runtime bridge remained open after ping failure", err)
		}
		time.Sleep(time.Millisecond)
	}
}

// A close that is stopping the sandbox's conversation is pending:
// 202 with its state, repeated with the same key until it goes on.
func TestStoppingCloseAnswersAccepted(t *testing.T) {
	w := httptest.NewRecorder()
	terminalAPI{}.writeCloseOperation(w, httptest.NewRequest("POST", "/v1/sessions/s/close", nil), "owner",
		terminal.CloseOperation{ID: "op", SessionID: "s", State: terminal.CloseStopping}, nil)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"state":"stopping"`) {
		t.Fatalf("stopping = %d %s", w.Code, w.Body.String())
	}
}
