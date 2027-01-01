package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/session"
)

type sandboxSettingsFixture struct {
	count session.SandboxCount
	names session.NameSetting
	// failReads fails every read after the next save.
	failReads, unreadable bool
}

func (f *sandboxSettingsFixture) LoadSandboxCount(context.Context, string) (session.SandboxCount, error) {
	if f.unreadable {
		return session.SandboxCount{}, errors.New("unreadable")
	}
	return f.count, nil
}

func (f *sandboxSettingsFixture) SaveSandboxMaximum(_ context.Context, revision int64, maximum int) error {
	if maximum > session.MaxSandboxLimit {
		return session.ErrInvalidSandboxMaximum
	}
	if revision != f.count.Revision {
		return session.ErrSandboxCountConflict
	}
	f.count.Maximum, f.count.Revision = maximum, revision+1
	f.unreadable = f.failReads
	return nil
}

func (f *sandboxSettingsFixture) LoadSandboxNames(context.Context, string) (session.NameSetting, error) {
	return f.names, nil
}

func (f *sandboxSettingsFixture) SaveSandboxNames(_ context.Context, _ string, revision int64, set string) (session.NameSetting, error) {
	if !session.KnownNameSet(set) {
		return session.NameSetting{}, session.ErrUnknownNameSet
	}
	if revision != f.names.Revision {
		return session.NameSetting{}, session.ErrNameSettingConflict
	}
	f.names = session.NameSetting{Set: set, Revision: revision + 1}
	return f.names, nil
}

func TestSandboxCountAndNameSettings(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	service, err := auth.NewService(&tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	const site = "https://pandbox.example"
	fixture := &sandboxSettingsFixture{
		count: session.SandboxCount{Used: 32, Maximum: session.DefaultSandboxLimit, Ceiling: session.MaxSandboxLimit},
		names: session.NameSetting{Set: session.DefaultNameSet},
	}
	mux := http.NewServeMux()
	api := authAPI{service: service, publicOrigin: site}
	registerSandboxCount(mux, api, fixture)
	registerSandboxNames(mux, api, fixture, nil)
	const count, names = "/v1/settings/sandbox-count", "/v1/settings/sandbox-names"
	check := func(method, path, body string, status int, want string) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", site)
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, request)
		if recorder.Code != status || !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("%s %s %s = %d %s, want %d %s", method, path, body, recorder.Code, recorder.Body, status, want)
		}
	}
	for _, test := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"GET", count, "", 200, `{"used":32,"maximum":32,"ceiling":100,"revision":0}`},
		{"PUT", count, `{"maximum":40}`, 400, `"code":"invalid_request"`},
		{"PUT", count, `{"expected_revision":0,"maximum":101}`, 400, "a whole number from 1 to 100"},
		{"PUT", count, `{"expected_revision":0,"maximum":40}`, 200, `{"used":32,"maximum":40,"ceiling":100,"revision":1}`},
		{"PUT", count, `{"expected_revision":0,"maximum":50}`, 409, "Saved maximum: 40."},
		{"GET", names, "", 200, `{"set":"space","revision":0,"sets":[{"key":"space","label":"Space","examples":["mars","jupiter","saturn"]},`},
		{"PUT", names, `{"expected_revision":0}`, 400, `"code":"invalid_request"`},
		{"PUT", names, `{"expected_revision":0,"set":"moons"}`, 400, `"code":"unknown_name_set"`},
		{"PUT", names, `{"expected_revision":0,"set":"nato"}`, 200, `{"set":"nato","revision":1,`},
		{"PUT", names, `{"expected_revision":0,"set":"fruits"}`, 409, "Saved set: nato."},
	} {
		check(test.method, test.path, test.body, test.status, test.want)
	}
	fixture.failReads = true
	check("PUT", count, `{"expected_revision":1,"maximum":45}`, 200, `{"used":32,"maximum":45,"ceiling":100,"revision":2}`)
	for _, maximum := range []string{"0", "101"} {
		check("PUT", count, `{"expected_revision":2,"maximum":`+maximum+`}`, 400, "a whole number from 1 to 100")
	}
	check("PUT", count, `{"expected_revision":2,"maximum":50}`, 503, `"code":"sandbox_count_unavailable"`)
	if fixture.count.Maximum != 45 {
		t.Fatalf("an unavailable setting was saved: %+v", fixture.count)
	}
}

func TestMobileSandboxCount(t *testing.T) {
	fixture := &sandboxSettingsFixture{count: session.SandboxCount{Used: 7, Maximum: 32, Ceiling: session.MaxSandboxLimit, Revision: 3}}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.SandboxCount = fixture })
	token := f.signIn()
	const path = "/v1/settings/sandbox-count"
	read := func() *httptest.ResponseRecorder {
		return f.serve(withBearer(httptest.NewRequest(http.MethodGet, path, nil), token))
	}
	goldenMobileResponse(t, "sandbox_count.json", read())
	fixture.unreadable = true
	if result := read(); result.Code != http.StatusServiceUnavailable || !strings.Contains(result.Body.String(), `"code":"sandbox_count_unavailable"`) {
		t.Fatalf("failed read = %d %s", result.Code, result.Body)
	}
	fixture.unreadable = false
	change := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"expected_revision":3,"maximum":40}`))
	change.Header.Set("Content-Type", "application/json")
	if result := f.serve(withBearer(change, token)); result.Code != http.StatusForbidden || !strings.Contains(result.Body.String(), `"code":"mobile_route_forbidden"`) {
		t.Fatalf("change = %d %s", result.Code, result.Body)
	}
	if fixture.count.Maximum != 32 {
		t.Fatalf("a device changed the maximum: %+v", fixture.count)
	}
}
