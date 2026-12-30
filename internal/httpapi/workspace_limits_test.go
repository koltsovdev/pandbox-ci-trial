package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type workspaceLimitsFixture struct {
	state appRuntime.WorkspaceLimitsState
	err   error
	calls int
}

func (f *workspaceLimitsFixture) WorkspaceLimits(context.Context) (appRuntime.WorkspaceLimitsState, error) {
	f.calls++
	return f.state, f.err
}

func (f *workspaceLimitsFixture) SaveWorkspaceLimits(ctx context.Context, revision int64, cpu int, memoryGB int64) (appRuntime.WorkspaceLimitsState, error) {
	if f.err == nil {
		f.state.Settings = appRuntime.WorkspaceLimitSettings{Revision: revision + 1, CPUPercent: cpu, MemoryGB: memoryGB}
	}
	return f.WorkspaceLimits(ctx)
}

func (f *workspaceLimitsFixture) ReapplyWorkspaceLimits(ctx context.Context, revision int64) (appRuntime.WorkspaceLimitsState, error) {
	if revision == f.state.Settings.Revision && f.err == nil {
		f.state.Apply = &appRuntime.WorkspaceLimitApplication{Total: new(int)}
	}
	return f.WorkspaceLimits(ctx)
}

func TestWorkspaceLimitsHTTPContract(t *testing.T) {
	const path = "/v1/settings/sandbox-limits"
	const reapplyPath = path + "/reapply"
	const origin = "https://pandbox.example"
	const save = `{"expected_revision":0,"cpu_percent":80,"memory_gb":2}`
	const reapply = `{"expected_revision":1}`
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	service, err := auth.NewService(&tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &workspaceLimitsFixture{}
	mux := http.NewServeMux()
	workspaceLimitsAPI{service: fixture, auth: authAPI{service: service, publicOrigin: origin}}.register(mux)
	call := func(method, url, body, credential, requestOrigin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", requestOrigin)
		if credential == "owner" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential == "bearer" {
			req.Header.Set("Authorization", "Bearer fixture-token")
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		return response
	}
	expectError := func(response *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		var body struct{ Error struct{ Code string } }
		err := json.Unmarshal(response.Body.Bytes(), &body)
		if response.Code != status || err != nil || body.Error.Code != code {
			t.Fatalf("status=%d body=%s, want status=%d code=%s", response.Code, response.Body, status, code)
		}
	}

	expectError(call("GET", path, "", "", origin), 401, "unauthorized")
	expectError(call("GET", path, "", "bearer", origin), 403, "browser_owner_required")
	for _, mutation := range []struct{ method, path, body string }{
		{"PUT", path, save}, {"POST", reapplyPath, reapply},
	} {
		expectError(call(mutation.method, mutation.path, mutation.body, "", origin), 401, "unauthorized")
		expectError(call(mutation.method, mutation.path, mutation.body, "bearer", origin), 400, "ambiguous_credentials")
		for _, untrusted := range []string{"", "https://other.example"} {
			expectError(call(mutation.method, mutation.path, mutation.body, "owner", untrusted), 403, "origin_forbidden")
		}
	}
	for _, body := range []string{
		`{"cpu_percent":80,"memory_gb":2}`, `{"expected_revision":-1,"cpu_percent":80,"memory_gb":2}`,
		`{"expected_revision":0,"memory_gb":2}`, `{"expected_revision":0,"cpu_percent":80}`,
	} {
		expectError(call("PUT", path, body, "owner", origin), 400, "invalid_request")
	}
	for _, body := range []string{`{}`, `{"expected_revision":-1}`} {
		expectError(call("POST", reapplyPath, body, "owner", origin), 400, "invalid_request")
	}
	if fixture.calls != 0 {
		t.Fatalf("rejected requests reached the service %d times", fixture.calls)
	}

	for _, test := range []struct {
		method, path, body string
		want               appRuntime.WorkspaceLimitSettings
	}{
		{"GET", path, "", appRuntime.WorkspaceLimitSettings{}},
		{"PUT", path, save, appRuntime.WorkspaceLimitSettings{Revision: 1, CPUPercent: 80, MemoryGB: 2}},
		{"POST", reapplyPath, reapply, appRuntime.WorkspaceLimitSettings{Revision: 1, CPUPercent: 80, MemoryGB: 2}},
	} {
		response := call(test.method, test.path, test.body, "owner", origin)
		var got appRuntime.WorkspaceLimitsState
		err := json.Unmarshal(response.Body.Bytes(), &got)
		if response.Code != 200 || err != nil || got.Settings != test.want || (got.Apply != nil) != (test.method == "POST") {
			t.Fatalf("%s %s status=%d body=%s", test.method, test.path, response.Code, response.Body)
		}
	}

	const private = "internal fixture failure detail"
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{appRuntime.ErrInvalidWorkspaceLimits, 400, "invalid_sandbox_limits"},
		{appRuntime.ErrWorkspaceLimitConflict, 409, "revision_conflict"},
		{appRuntime.ErrWorkspaceLimitsUnset, 409, "sandbox_limits_unset"},
		{appRuntime.ErrWorkspaceLimitsAutomatic, 409, "sandbox_limits_automatic"},
		{appRuntime.ErrWorkspaceCapacityUnknown, 503, "engine_capacity_unknown"},
		{errors.New(private), 503, "sandbox_limits_unavailable"},
	} {
		fixture.err = test.err
		response := call("POST", reapplyPath, reapply, "owner", origin)
		expectError(response, test.status, test.code)
		if strings.Contains(response.Body.String(), private) {
			t.Fatalf("response leaked service error: %s", response.Body)
		}
	}
}
