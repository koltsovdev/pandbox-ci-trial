package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/pquerna/otp/totp"
)

func decodeBody(t *testing.T, result *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", result.Body.String(), err)
	}
	return body
}

func TestMobileConfigIsPublicAndMinimal(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	plain := f.serve(httptest.NewRequest(http.MethodGet, mobileConfigPath, nil))
	if plain.Code != http.StatusOK || plain.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("config = %d %v", plain.Code, plain.Header())
	}
	want := `{"mobile_access":{"account_settings":true,"agent_connections":true,"api_connection_edit":true,"available":true,"checked_deletion":true,"component_refresh":true,"environment_connections":true,"environment_create":true,"environment_delete":true,"environment_edit":true,"feed_around_seq":true,"integration_edit":true,"integration_icons":true,"integration_status":true,"merge_undo":true,"messenger_options":true,"messenger_settings":true,"preparation_queue":true,"question_undo":true,"resource_limits":true,"resource_usage":true,"sandbox_count":true,"sandbox_details":true,"service_token_revoke":true,"two_factor_status":true,"two_step_login":true,"unread":true},"product":"pandbox","supported_mobile_api_versions":[1]}`
	if got, _ := json.Marshal(decodeBody(t, plain)); string(got) != want {
		t.Fatalf("config body = %s, want %s", got, want)
	}
	if strings.Contains(plain.Body.String(), "resource_settings") {
		t.Fatal("an installed app would lower the limits without asking the user")
	}
	// Any credential, valid or not, is ignored.
	requests := []*http.Request{
		withBearer(httptest.NewRequest(http.MethodGet, mobileConfigPath, nil), token),
		withBearer(httptest.NewRequest(http.MethodGet, mobileConfigPath, nil), auth.MobileTokenPrefix+"garbage"),
		withBrowser(withBearer(httptest.NewRequest(http.MethodGet, mobileConfigPath, nil), token), f.browser, false),
	}
	twoHeaders := httptest.NewRequest(http.MethodGet, mobileConfigPath, nil)
	twoHeaders.Header.Add("Authorization", "Bearer "+token)
	twoHeaders.Header.Add("Authorization", "Bearer other")
	requests = append(requests, twoHeaders)
	for _, request := range requests {
		if result := f.serve(request); result.Code != http.StatusOK || result.Body.String() != plain.Body.String() {
			t.Fatalf("config with credentials = %d %s", result.Code, result.Body.String())
		}
	}

	insecure := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.PublicOrigin = "http://pandbox.example" })
	want = `{"mobile_access":{"account_settings":true,"agent_connections":true,"api_connection_edit":true,"available":false,"checked_deletion":true,"component_refresh":true,"environment_connections":true,"environment_create":true,"environment_delete":true,"environment_edit":true,"feed_around_seq":true,"integration_edit":true,"integration_icons":true,"integration_status":true,"merge_undo":true,"messenger_options":true,"messenger_settings":true,"preparation_queue":true,"question_undo":true,"resource_limits":true,"resource_usage":true,"sandbox_count":true,"sandbox_details":true,"service_token_revoke":true,"two_factor_status":true,"two_step_login":true,"unavailable_reason":"https_origin_required","unread":true},"product":"pandbox","supported_mobile_api_versions":[1]}`
	if got, _ := json.Marshal(decodeBody(t, insecure.serve(httptest.NewRequest(http.MethodGet, mobileConfigPath, nil)))); string(got) != want {
		t.Fatalf("config without HTTPS = %s", got)
	}
	wantError(t, insecure.serve(jsonRequest(http.MethodPost, mobileLoginPath, insecure.loginBody(insecure.nextRecovery()))), http.StatusForbidden, "mobile_unavailable")
	unset := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.PublicOrigin = "" })
	wantError(t, unset.serve(jsonRequest(http.MethodPost, mobileLoginPath, unset.loginBody(unset.nextRecovery()))), http.StatusForbidden, "mobile_unavailable")
	// A token issued earlier is refused while sign-in is unavailable, without
	// telling the client to drop it.
	gate := mobileGate{service: f.service, mux: f.registry.mux, available: false, next: f.registry.mux}
	result := httptest.NewRecorder()
	gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), token))
	wantError(t, result, http.StatusForbidden, "mobile_unavailable")
	// Also before the route and before any read: a revoked token on a closed
	// route gets the same answer, and storage is not consulted.
	if err := f.service.RevokeAllMobileDevices(context.Background(), auth.OwnerID); err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	f.store.deviceReadErr = errors.New("must not be read")
	f.store.mu.Unlock()
	for _, target := range []string{mobileSessionPath, "/v1/sessions"} {
		result = httptest.NewRecorder()
		gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, target, nil), token))
		wantError(t, result, http.StatusForbidden, "mobile_unavailable")
	}
	// Malformed headers and tokens still answer first.
	result = httptest.NewRecorder()
	gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), auth.MobileTokenPrefix+"short"))
	wantMobile401(t, result, "invalid")
}

func TestMobileLoginHTTP(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	result := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery())))
	if result.Code != http.StatusOK || result.Header().Get("Cache-Control") != "no-store" || len(result.Result().Cookies()) != 0 {
		t.Fatalf("sign-in = %d %v", result.Code, result.Header())
	}
	for name := range result.Header() {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") || strings.EqualFold(name, "WWW-Authenticate") {
			t.Fatalf("sign-in sets %s", name)
		}
	}
	var body struct {
		Token     string `json:"token"`
		TokenType string `json:"token_type"`
		ExpiresAt string `json:"expires_at"`
		Device    struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Platform  string `json:"platform"`
			CreatedAt string `json:"created_at"`
			ExpiresAt string `json:"expires_at"`
		} `json:"device"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !auth.WellFormedMobileToken(body.Token) || body.TokenType != "Bearer" || body.ExpiresAt != body.Device.ExpiresAt ||
		body.Device.Name != "Owner's iPhone" || body.Device.Platform != "ios" || len(decodeBody(t, result)) != 4 {
		t.Fatalf("sign-in body = %s", result.Body.String())
	}
	created, err := time.Parse(time.RFC3339Nano, body.Device.CreatedAt)
	if err != nil || created.Nanosecond()%int(time.Millisecond) != 0 {
		t.Fatalf("created_at %q is not millisecond precision", body.Device.CreatedAt)
	}
	for _, field := range []string{"token_hash", "session_version", "factor", "epoch", "owner_id", "revoked", "password"} {
		if strings.Contains(result.Body.String(), field) {
			t.Fatalf("sign-in body exposes %s: %s", field, result.Body.String())
		}
	}
	session := f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), body.Token))
	if session.Code != http.StatusOK {
		t.Fatalf("session = %d %s", session.Code, session.Body.String())
	}
	var read struct {
		ExpiresAt string `json:"expires_at"`
		Device    struct {
			CreatedAt string `json:"created_at"`
			ExpiresAt string `json:"expires_at"`
		} `json:"device"`
		Owner map[string]string `json:"owner"`
	}
	_ = json.Unmarshal(session.Body.Bytes(), &read)
	if read.Device.CreatedAt != body.Device.CreatedAt || read.Device.ExpiresAt != body.Device.ExpiresAt || read.ExpiresAt != body.ExpiresAt ||
		len(read.Owner) != 1 || read.Owner["username"] != "owner" || session.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("session body %s does not repeat sign-in %s", session.Body.String(), result.Body.String())
	}

	// Credentials besides the body are refused.
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	for name, request := range map[string]*http.Request{
		"service bearer": withBearer(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody("unused")), serviceToken),
		"mobile bearer":  withBearer(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody("unused")), body.Token),
		"browser cookie": withBrowser(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody("unused")), f.browser, true),
		"other scheme": func() *http.Request {
			r := jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody("unused"))
			r.Header.Set("Authorization", "Basic b3duZXI=")
			return r
		}(),
	} {
		result := f.serve(request)
		if result.Code != http.StatusBadRequest {
			t.Fatalf("%s: sign-in = %d %s", name, result.Code, result.Body.String())
		}
	}

	shape := f.loginBody("")
	wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginPath, shape)), http.StatusBadRequest, "invalid_request")
	extra := f.loginBody("unused")
	extra["remember"] = "yes"
	wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginPath, extra)), http.StatusBadRequest, "invalid_json")
	form := httptest.NewRequest(http.MethodPost, mobileLoginPath, strings.NewReader("username=owner"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wantError(t, f.serve(form), http.StatusUnsupportedMediaType, "unsupported_media_type")
	wrong := f.loginBody(f.recovery[len(f.recovery)-1])
	wrong["password"] = "wrong password value"
	result = f.serve(jsonRequest(http.MethodPost, mobileLoginPath, wrong))
	wantError(t, result, http.StatusUnauthorized, "invalid_credentials")
	if result.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("password sign-in answered with WWW-Authenticate")
	}

	plain := newMobileHTTPFixture(t, false, nil)
	body2 := plain.loginBody("")
	body2["code"] = "123456"
	delete(body2, "recovery_code")
	wantError(t, plain.serve(jsonRequest(http.MethodPost, mobileLoginPath, body2)), http.StatusForbidden, "two_factor_not_enabled")
}

func TestMobileLoginSharesTheBrowserRateLimit(t *testing.T) {
	webLogin := func(f *mobileHTTPFixture, password string) *httptest.ResponseRecorder {
		request := jsonRequest(http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "owner", "password": password})
		request.Header.Set("Origin", mobileHTTPOrigin)
		return f.serve(request)
	}
	f := newMobileHTTPFixture(t, true, nil)
	for i := 0; i < 5; i++ {
		webLogin(f, "wrong password value")
	}
	result := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery())))
	wantError(t, result, http.StatusTooManyRequests, "rate_limited")
	if result.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}

	f = newMobileHTTPFixture(t, true, nil)
	wrong := f.loginBody("unused")
	wrong["password"] = "wrong password value"
	for i := 0; i < 5; i++ {
		f.serve(jsonRequest(http.MethodPost, mobileLoginPath, wrong))
	}
	wantError(t, webLogin(f, mobileHTTPPassword), http.StatusTooManyRequests, "rate_limited")
}

// A malformed sign-in is refused before an attempt is spent, so it cannot
// lock the browser out of the shared budget.
func TestMobileLoginShapeErrorsSpendNoAttempt(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	shapes := []func(map[string]string){
		func(b map[string]string) { b["device_platform"] = "android" },
		func(b map[string]string) { b["recovery_code"], b["code"] = "", "12ab56" },
		func(b map[string]string) { b["code"] = "123456" },
		func(b map[string]string) { b["device_name"] = "" },
		func(b map[string]string) { b["password"] = "" },
		func(b map[string]string) { b["password"] = "wrong password value"; b["device_platform"] = "" },
	}
	for round := 0; round < 2; round++ {
		for _, shape := range shapes {
			body := f.loginBody("unused")
			shape(body)
			wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginPath, body)), http.StatusBadRequest, "invalid_request")
		}
	}
	web := jsonRequest(http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "owner", "password": mobileHTTPPassword})
	web.Header.Set("Origin", mobileHTTPOrigin)
	if result := f.serve(web); result.Code != http.StatusOK {
		t.Fatalf("browser sign-in after malformed mobile requests = %d %s", result.Code, result.Body.String())
	}
	// A well-formed request still spends one (TestMobileLoginSharesTheBrowserRateLimit).
}

// The gate bounds the record of last use by the device's expiry, and asks
// the clock again after it: a device that expires while the record waits
// is refused and no handler runs with it. A client that goes away during
// the record is not answered as an expired device.
func TestMobileGateChecksExpiryAfterRecordingUse(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	reached := 0
	gate := mobileGate{service: f.service, mux: f.registry.mux, available: true, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		w.WriteHeader(http.StatusOK)
	})}
	// expireIn moves the device's expiry close and clears its last use, so
	// that the gate records use. Wall clock only, as stored times have.
	expireIn := func(token string, life time.Duration) time.Time {
		id, _, _ := strings.Cut(strings.TrimPrefix(token, auth.MobileTokenPrefix), ".")
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		device := f.store.devices[id]
		device.ExpiresAt, device.LastUsedAt = time.Now().Add(life).Round(0), nil
		f.store.devices[id] = device
		return device.ExpiresAt
	}

	token := f.signIn()
	expires := expireIn(token, 300*time.Millisecond)
	var deadline time.Time
	var bounded bool
	f.store.onTouch = func(ctx context.Context) {
		deadline, bounded = ctx.Deadline()
		// The record waits until its context ends: at the device's expiry.
		<-ctx.Done()
	}
	result := httptest.NewRecorder()
	gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), token))
	if !bounded || !deadline.Equal(expires) {
		t.Fatalf("record of last use ran with deadline %v (set %v), want the device expiry %v", deadline, bounded, expires)
	}
	if reached != 0 {
		t.Fatal("a handler ran for a device that expired during the request")
	}
	wantMobile401(t, result, "expired")

	// A cancelled request may end anywhere, but never as an expired device.
	other := f.signIn()
	expireIn(other, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	f.store.onTouch = func(context.Context) { cancel() }
	result = httptest.NewRecorder()
	gate.ServeHTTP(result, withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil).WithContext(ctx), other))
	var body struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(result.Body.Bytes(), &body)
	if result.Code == http.StatusUnauthorized && body.Error.Reason == string(auth.MobileExpired) {
		t.Fatalf("a cancelled request was answered as an expired device: %s", result.Body.String())
	}
}

// Sign-in refuses every credential with the same 400, whatever the gate
// would have said about the token or about availability.
func TestMobileLoginRefusesMobileTokensWith400(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	cfg := minimalHandlerConfig(t, f.service)
	cfg.PublicOrigin = "http://pandbox.example"
	closed, _, err := newRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name, served := range map[string]struct {
		handler http.Handler
		value   string
	}{
		"valid token, access off": {closed, "Bearer " + token},
		"broken token, access on": {f.handler, "Bearer " + auth.MobileTokenPrefix + "broken"},
		"valid token, access on":  {f.handler, "Bearer " + token},
		"tab, access on":          {f.handler, "Bearer\t" + token},
		"no scheme, access off":   {closed, token},
	} {
		request := jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery()))
		request.Header.Set("Authorization", served.value)
		result := httptest.NewRecorder()
		served.handler.ServeHTTP(result, request)
		wantError(t, result, http.StatusBadRequest, "ambiguous_credentials")
		if result.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("%s: WWW-Authenticate on sign-in", name)
		}
	}
}

// Config answers every method ServeMux maps to it, HEAD included, whatever
// credential comes with the request and whether mobile access is on.
func TestMobileConfigAnswersHEADWithAnyCredential(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	cfg := minimalHandlerConfig(t, f.service)
	cfg.PublicOrigin = "http://pandbox.example"
	closed, _, err := newRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, handler := range []http.Handler{f.handler, closed} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, values := range [][]string{nil, {"Bearer " + token}, {"Bearer " + auth.MobileTokenPrefix + "broken"}, {"Bearer\t" + token}, {"Bearer " + token, "Bearer " + token}} {
				request := httptest.NewRequest(method, mobileConfigPath, nil)
				for _, value := range values {
					request.Header.Add("Authorization", value)
				}
				result := httptest.NewRecorder()
				handler.ServeHTTP(result, request)
				if result.Code != http.StatusOK || result.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("%s config with %q = %d", method, values, result.Code)
				}
			}
		}
	}
}

// For requests without a mobile-family credential the gate is transparent:
// the same status, headers and body as the routes without it.
func TestMobileGateLeavesOtherRequestsUnchanged(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	gated := mobileGate{service: f.service, mux: f.registry.mux, available: true, next: f.registry.mux}
	credentials := map[string]func(*http.Request){
		"none": func(*http.Request) {},
		"two bearers": func(r *http.Request) {
			r.Header.Add("Authorization", "Bearer "+serviceToken)
			r.Header.Add("Authorization", "Bearer other")
		},
		"basic": func(r *http.Request) { r.Header.Set("Authorization", "Basic b3duZXI6cGFzc3dvcmQ=") },
		"cookie and bearer": func(r *http.Request) {
			withBrowser(r, f.browser, true).Header.Set("Authorization", "Bearer "+serviceToken)
		},
		"service bearer": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+serviceToken) },
		"service tab":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer\t"+serviceToken) },
	}
	targets := []struct{ method, path string }{
		{http.MethodGet, mobileSessionPath}, {http.MethodPost, mobileLogoutPath}, {http.MethodGet, mobileDevicesPath},
		{http.MethodDelete, mobileDevicesPath}, {http.MethodPost, mobileLoginPath}, {http.MethodGet, "/api/v1/auth/me"},
		{http.MethodGet, "/api/v1/service-tokens"}, {http.MethodGet, "/v1/nothing-here"}, {http.MethodHead, mobileSessionPath},
	}
	// Accepted requests too, each with an expectation of its own first: a
	// browser session alone, and a service token on a route behind
	// sessionAPI.authorize that names the kind of credential it saw.
	const probePath = "/v1/test/gate-probe"
	f.registry.mux.HandleFunc("GET "+probePath, sessionAPI{auth: authAPI{service: f.service}}.authorize("sessions:read",
		func(w http.ResponseWriter, r *http.Request, owner string) {
			writeJSON(w, http.StatusOK, map[string]string{"probe": "reached", "owner": owner, "kind": requestAuthKind(r.Context())})
		}))
	accepted := []struct {
		name     string
		request  func() *http.Request
		wantBody string
	}{
		{"browser session", func() *http.Request {
			return withBrowser(httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil), f.browser, false)
		}, `"username":"owner"`},
		{"service token", func() *http.Request {
			return withBearer(httptest.NewRequest(http.MethodGet, probePath, nil), serviceToken)
		}, `{"kind":"` + authService + `","owner":"owner","probe":"reached"}`},
	}
	for _, c := range accepted {
		results := [2]*httptest.ResponseRecorder{}
		for i, handler := range []http.Handler{f.registry.mux, gated} {
			results[i] = httptest.NewRecorder()
			handler.ServeHTTP(results[i], c.request())
		}
		for i, result := range results {
			if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), c.wantBody) {
				t.Fatalf("%s (gated=%v) = %d %s, want 200 with %s", c.name, i == 1, result.Code, result.Body.String(), c.wantBody)
			}
		}
		if !reflect.DeepEqual(results[0].Header(), results[1].Header()) || results[0].Body.String() != results[1].Body.String() {
			t.Fatalf("%s: without gate %v %s, with gate %v %s", c.name, results[0].Header(), results[0].Body.String(), results[1].Header(), results[1].Body.String())
		}
	}

	for name, credential := range credentials {
		for _, target := range targets {
			results := [2]*httptest.ResponseRecorder{}
			for i, handler := range []http.Handler{f.registry.mux, gated} {
				request := httptest.NewRequest(target.method, target.path, strings.NewReader(`{}`))
				request.Header.Set("Content-Type", "application/json")
				credential(request)
				results[i] = httptest.NewRecorder()
				handler.ServeHTTP(results[i], request)
			}
			plain, through := results[0], results[1]
			if plain.Code != through.Code || !reflect.DeepEqual(plain.Header(), through.Header()) || plain.Body.String() != through.Body.String() {
				t.Fatalf("%s %s %s: without gate %d %v %s, with gate %d %v %s", name, target.method, target.path,
					plain.Code, plain.Header(), plain.Body.String(), through.Code, through.Header(), through.Body.String())
			}
		}
	}
}

func TestMobileSessionAndLogout(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	session := func() *httptest.ResponseRecorder {
		return f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), token))
	}
	logout := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, mobileLogoutPath, strings.NewReader(body))
		return f.serve(withBearer(request, token))
	}
	wantError(t, logout(`{"device_id":"someone-else"}`), http.StatusBadRequest, "invalid_request")
	if result := session(); result.Code != http.StatusOK {
		t.Fatalf("session after refused logout = %d", result.Code)
	}
	result := logout("")
	if result.Code != http.StatusNoContent || result.Body.Len() != 0 {
		t.Fatalf("logout = %d %q", result.Code, result.Body.String())
	}
	wantMobile401(t, session(), "revoked")
	wantMobile401(t, logout(""), "revoked")

	other := f.signIn()
	id, _, _ := strings.Cut(strings.TrimPrefix(other, auth.MobileTokenPrefix), ".")
	for _, value := range []string{auth.MobileTokenPrefix + id + "." + strings.Repeat("A", 43), auth.MobileTokenPrefix + "short", other + "x"} {
		wantMobile401(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), value)), "invalid")
	}
	f.store.mu.Lock()
	f.store.deviceReadErr = errors.New("connection reset")
	f.store.mu.Unlock()
	result = f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), other))
	wantError(t, result, http.StatusServiceUnavailable, "dependency_unavailable")
	if result.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("storage failure answered as an invalid token")
	}
	f.store.mu.Lock()
	f.store.deviceReadErr = nil
	f.store.mu.Unlock()

	if _, err := f.service.ChangePassword(context.Background(), f.browserPrincipal(), "another correct horse battery", "another correct horse battery"); err != nil {
		t.Fatal(err)
	}
	wantMobile401(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), other)), "credentials_changed")
}

func TestMobileAuthorizationHeaderIsReadStrictly(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	request := func(values ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, mobileSessionPath, nil)
		for _, value := range values {
			r.Header.Add("Authorization", value)
		}
		return r
	}
	for _, value := range []string{"Bearer " + token, "bearer " + token, "BEARER " + token, "Bearer   " + token} {
		if result := f.serve(request(value)); result.Code != http.StatusOK {
			t.Fatalf("%q = %d %s", value, result.Code, result.Body.String())
		}
	}
	for name, r := range map[string]*http.Request{
		"two headers":        request("Bearer "+token, "Bearer "+token),
		"mobile and service": request("Bearer "+serviceToken, "Bearer "+token),
		"comma list":         request("Bearer " + token + ", Bearer " + serviceToken),
		"comma list second":  request("Bearer " + serviceToken + ", Bearer " + token),
		"other scheme":       request("Token " + token),
		"no scheme":          request(token),
		"trailing part":      request("Bearer " + token + " extra"),
		"tab separator":      request("Bearer\t" + token),
		"tab and service":    request("Bearer\t"+token, "Bearer "+serviceToken),
		"tab and cookie":     withBrowser(request("Bearer\t"+token), f.browser, true),
		"tab in a list":      request("Bearer " + serviceToken + ",\tBearer\t" + token),
	} {
		result := f.serve(r)
		if result.Code != http.StatusBadRequest || !strings.Contains(result.Body.String(), "invalid_authorization") {
			t.Fatalf("%s = %d %s", name, result.Code, result.Body.String())
		}
	}
	for _, scheme := range []string{"Bearer ", "bearer "} {
		wantError(t, f.serve(withBrowser(request(scheme+token), f.browser, true)), http.StatusBadRequest, "ambiguous_credentials")
	}
	// A mobile token outside the Authorization header is no credential, and
	// other headers do not switch the kind.
	query := httptest.NewRequest(http.MethodGet, mobileSessionPath+"?access_token="+token, nil)
	cookie := httptest.NewRequest(http.MethodGet, mobileSessionPath, nil)
	cookie.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	spoofed := httptest.NewRequest(http.MethodGet, mobileSessionPath, nil)
	spoofed.Header.Set("X-Pandbox-Auth-Kind", authMobile)
	spoofed.Header.Set("Origin", mobileHTTPOrigin)
	for name, r := range map[string]*http.Request{"query": query, "cookie": cookie, "spoofed": spoofed, "service token": request("Bearer " + serviceToken), "browser": withBrowser(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), f.browser, true)} {
		result := f.serve(r)
		if result.Code != http.StatusUnauthorized {
			t.Fatalf("%s = %d %s", name, result.Code, result.Body.String())
		}
	}
	if _, err := f.service.AuthenticateService(context.Background(), token, "sessions:read"); err == nil {
		t.Fatal("mobile token accepted as a service token")
	}
}

func TestMobileDeviceManagementIsBrowserOnly(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	first, second := f.signIn(), f.signIn()
	firstID, _, _ := strings.Cut(strings.TrimPrefix(first, auth.MobileTokenPrefix), ".")
	list := func(r *http.Request) *httptest.ResponseRecorder { return f.serve(r) }
	listed := list(withBrowser(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil), f.browser, false))
	if listed.Code != http.StatusOK || listed.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list = %d %s", listed.Code, listed.Body.String())
	}
	var devices struct {
		Devices []map[string]any `json:"devices"`
	}
	_ = json.Unmarshal(listed.Body.Bytes(), &devices)
	if len(devices.Devices) != 2 {
		t.Fatalf("listed %s", listed.Body.String())
	}
	for _, device := range devices.Devices {
		for key := range device {
			if !map[string]bool{"id": true, "name": true, "platform": true, "created_at": true, "expires_at": true, "last_used_at": true}[key] {
				t.Fatalf("device exposes %q: %s", key, listed.Body.String())
			}
		}
	}
	if strings.Contains(listed.Body.String(), strings.SplitN(first, ".", 3)[2]) {
		t.Fatal("list exposes a token")
	}

	_, serviceToken, _ := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:read"})
	wantError(t, list(withBearer(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil), first)), http.StatusForbidden, "mobile_route_forbidden")
	wantError(t, list(withBearer(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil), serviceToken)), http.StatusBadRequest, "ambiguous_credentials")
	wantError(t, list(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil)), http.StatusUnauthorized, "unauthorized")
	wantError(t, f.serve(withBearer(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/"+firstID, nil), second)), http.StatusForbidden, "mobile_route_forbidden")

	wantError(t, f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/"+firstID, nil), f.browser, false)), http.StatusForbidden, "origin_forbidden")
	if result := f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), first)); result.Code != http.StatusOK {
		t.Fatal("a refused revocation took effect")
	}
	wantError(t, f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/not-an-id", nil), f.browser, true)), http.StatusBadRequest, "invalid_request")

	// A browser session that owes its second-factor recheck cannot revoke.
	f.store.mu.Lock()
	saved := map[string]auth.WebSession{}
	for hash, session := range f.store.sessions {
		saved[hash] = session
		session.MFAVerifiedAt = nil
		f.store.sessions[hash] = session
	}
	f.store.mu.Unlock()
	wantError(t, f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/"+firstID, nil), f.browser, true)), http.StatusForbidden, "mfa_required")
	wantError(t, f.serve(withBrowser(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil), f.browser, false)), http.StatusForbidden, "mfa_required")
	f.store.mu.Lock()
	f.store.sessions = saved
	f.store.mu.Unlock()

	if result := f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/"+firstID, nil), f.browser, true)); result.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", result.Code, result.Body.String())
	}
	wantMobile401(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), first)), "revoked")
	if result := f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), second)); result.Code != http.StatusOK {
		t.Fatal("revoking one device signed out another")
	}
	if result := f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath+"/"+firstID, nil), f.browser, true)); result.Code != http.StatusNoContent {
		t.Fatal("repeated revocation is not idempotent")
	}
	if result := f.serve(withBrowser(httptest.NewRequest(http.MethodDelete, mobileDevicesPath, nil), f.browser, true)); result.Code != http.StatusNoContent {
		t.Fatalf("revoke all = %d %s", result.Code, result.Body.String())
	}
	wantMobile401(t, f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), second)), "revoked")
	listed = list(withBrowser(httptest.NewRequest(http.MethodGet, mobileDevicesPath, nil), f.browser, false))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"devices":[]`) {
		t.Fatalf("after revoke all: %d %s", listed.Code, listed.Body.String())
	}
}

func TestMobileCredentialsStayOutOfRequestLogs(t *testing.T) {
	var logs bytes.Buffer
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	recovery := f.nextRecovery()
	result := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(recovery)))
	var body struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(result.Body.Bytes(), &body)
	f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), body.Token))
	f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/sessions", nil), body.Token))
	// A storage failure is logged by the gate.
	f.store.mu.Lock()
	f.store.deviceReadErr = errors.New("connection reset")
	f.store.mu.Unlock()
	f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), body.Token))
	f.store.mu.Lock()
	f.store.deviceReadErr = nil
	f.store.mu.Unlock()
	f.serve(withBearer(httptest.NewRequest(http.MethodPost, mobileLogoutPath, nil), body.Token))
	f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), body.Token))
	parts := strings.SplitN(body.Token, ".", 3)
	device := f.store.devices[parts[1]]
	if !strings.Contains(logs.String(), "authenticate_mobile_device") {
		t.Fatalf("the storage failure was not logged: %s", logs.String())
	}
	for _, secret := range []string{body.Token, parts[2], device.TokenHash, mobileHTTPPassword, recovery} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("request log contains a credential: %s", logs.String())
		}
	}
}

func (f *mobileHTTPFixture) startBody() map[string]string {
	body := f.loginBody("")
	delete(body, "recovery_code")
	return body
}

func (f *mobileHTTPFixture) startGrant() string {
	f.t.Helper()
	body := f.startBody()
	body["model"], body["os_version"], body["app_version"] = "Phone", "26.1", "1.2"
	result := f.serve(jsonRequest(http.MethodPost, mobileLoginStartPath, body))
	var challenge struct {
		Grant     string    `json:"grant"`
		ExpiresAt time.Time `json:"expires_at"`
		Next      string    `json:"next_action"`
	}
	if result.Code != http.StatusOK || result.Header().Get("Cache-Control") != "no-store" || len(result.Result().Cookies()) != 0 ||
		json.Unmarshal(result.Body.Bytes(), &challenge) != nil || len(decodeBody(f.t, result)) != 3 ||
		challenge.Next != "verify_mfa" || len(challenge.Grant) != 43 || !challenge.ExpiresAt.After(time.Now()) {
		f.t.Fatalf("unexpected login challenge (status %d)", result.Code)
	}
	return challenge.Grant
}

func TestMobileTwoStepHTTPAndCredentialRedaction(t *testing.T) {
	var logs, audit bytes.Buffer
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	f.service.SetAuditRecorder(func(event auth.AuditEvent) {
		if err := json.NewEncoder(&audit).Encode(event); err != nil {
			t.Fatal(err)
		}
	})
	grant := f.startGrant()
	complete := func(body map[string]string) *httptest.ResponseRecorder {
		body["grant"] = grant
		return f.serve(jsonRequest(http.MethodPost, mobileLoginCompletePath, body))
	}
	recovery := f.nextRecovery()
	wantError(t, complete(map[string]string{"recovery_code": recovery, "device_name": "replacement"}), 400, "invalid_json")
	wantError(t, complete(map[string]string{"recovery_code": recovery, "code": "123456"}), 400, "invalid_request")
	wantError(t, complete(map[string]string{"recovery_code": "incorrect-recovery"}), 401, "invalid_credentials")

	// Exercise actual error logging on both routes, including a failed
	// attempt to persist the TOTP consumption.
	code, err := totp.GenerateCode(f.totpKey, time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	f.store.ownerWriteErr = errors.New("storage unavailable")
	wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginStartPath, f.startBody())), 503, "dependency_unavailable")
	wantError(t, complete(map[string]string{"code": code}), 503, "dependency_unavailable")
	f.store.ownerWriteErr = nil

	result := complete(map[string]string{"recovery_code": recovery})
	body := decodeBody(t, result)
	token, _ := body["token"].(string)
	device, _ := body["device"].(map[string]any)
	if result.Code != 200 || result.Header().Get("Cache-Control") != "no-store" || len(result.Result().Cookies()) != 0 ||
		len(body) != 4 || body["token_type"] != "Bearer" || !auth.WellFormedMobileToken(token) ||
		device["name"] != "Owner's iPhone" || len(device) != 5 || device["expires_at"] != body["expires_at"] {
		t.Fatalf("unexpected device response (status %d)", result.Code)
	}
	wantError(t, complete(map[string]string{"recovery_code": recovery}), 401, "login_challenge_expired")
	if strings.Count(logs.String(), "mobile_sign-in") < 2 || !strings.Contains(audit.String(), "mobile_login_started") ||
		!strings.Contains(audit.String(), "recovery_code_used") {
		t.Fatal("missing sign-in error logs or audit events")
	}
	for _, secret := range []string{mobileHTTPPassword, grant, token, recovery, "incorrect-recovery", `"` + code + `"`} {
		if strings.Contains(logs.String(), secret) || strings.Contains(audit.String(), secret) {
			t.Fatal("sign-in credential appeared in request log or audit")
		}
	}
}

func TestMobileTwoStepHTTPAttemptLimits(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	exchange := func(grant, recovery string) *httptest.ResponseRecorder {
		return f.serve(jsonRequest(http.MethodPost, mobileLoginCompletePath, map[string]string{"grant": grant, "recovery_code": recovery}))
	}
	first := f.startGrant()
	for range 4 {
		f.startGrant()
	}
	last := f.startGrant() // correct passwords clear the shared IP limiter
	recovery := f.nextRecovery()
	wantError(t, exchange(first, recovery), 401, "login_challenge_expired")
	for range 5 {
		web := jsonRequest(http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "unknown", "password": "incorrect"})
		web.Header.Set("Origin", mobileHTTPOrigin)
		if result := f.serve(web); result.Code != 401 {
			t.Fatalf("web failure = %d", result.Code)
		}
	}
	wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginStartPath, f.startBody())), 429, "rate_limited")
	if result := exchange(last, recovery); result.Code != 200 {
		t.Fatalf("IP limiter blocked second step: %d", result.Code)
	}
	wantError(t, f.serve(jsonRequest(http.MethodPost, mobileLoginStartPath, f.startBody())), 429, "rate_limited")

	f = newMobileHTTPFixture(t, true, nil)
	grant := f.startGrant()
	for range 5 {
		wantError(t, exchange(grant, "wrong"), 401, "invalid_credentials")
	}
	limited := exchange(grant, f.nextRecovery())
	wantError(t, limited, 429, "rate_limited")
	if limited.Header().Get("Retry-After") == "" || len(f.store.owner.MobileLoginGrants) != 1 {
		t.Fatal("missing retry information or grant consumed by rate limit")
	}
}

func TestMobileTwoStepHTTPRefusals(t *testing.T) {
	plain := newMobileHTTPFixture(t, false, nil)
	start := func(body map[string]string) *httptest.ResponseRecorder {
		return plain.serve(jsonRequest(http.MethodPost, mobileLoginStartPath, body))
	}
	badName, badPassword := plain.startBody(), plain.startBody()
	badName["username"], badPassword["password"] = "unknown", "wrong"
	a, b := start(badName), start(badPassword)
	wantError(t, a, 401, "invalid_credentials")
	if a.Code != b.Code || a.Body.String() != b.Body.String() {
		t.Fatal("wrong name and wrong password differ")
	}
	wantError(t, start(plain.startBody()), 403, "two_factor_not_enabled")
	wantError(t, start(plain.loginBody("extra")), 400, "invalid_json")
	insecure := newMobileHTTPFixture(t, false, func(cfg *HandlerConfig) { cfg.PublicOrigin = "http://pandbox.example" })
	for _, path := range []string{mobileLoginStartPath, mobileLoginCompletePath} {
		request := func() *http.Request { return jsonRequest(http.MethodPost, path, map[string]string{}) }
		wantError(t, insecure.serve(request()), 403, "mobile_unavailable")
		wantError(t, plain.serve(withBrowser(request(), plain.browser, true)), 400, "ambiguous_credentials")
		wantError(t, plain.serve(withBearer(request(), "other")), 400, "ambiguous_credentials")
	}
}
