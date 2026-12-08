package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type themeFixture struct {
	settings installation.ThemeSettings
}

func (f *themeFixture) LoadTheme(_ context.Context, _ string) (installation.ThemeSettings, error) {
	return f.settings, nil
}

func (f *themeFixture) SaveTheme(_ context.Context, _ string, expected int64, theme installation.Theme, style installation.SandboxNameStyle) (installation.ThemeSettings, error) {
	if expected != f.settings.Revision {
		return installation.ThemeSettings{}, installation.ErrThemeConflict
	}
	if style == "" {
		style = f.settings.SandboxNameStyle
	}
	f.settings = installation.ThemeSettings{Theme: theme, Revision: expected + 1, SandboxNameStyle: style}
	return f.settings, nil
}

func TestThemeSettingsRequireOwnerAndOriginAndCheckRevision(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	const site = "https://pandbox.example"
	fixture := &themeFixture{settings: installation.ThemeSettings{Theme: installation.DarkTheme}}
	mux := http.NewServeMux()
	themeAPI{store: fixture, auth: authAPI{service: service, publicOrigin: site}}.register(mux)
	call := func(method, body, credential, origin string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/settings/theme", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if credential == "cookie" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s status = %d, want %d: %s", method, body, response.Code, status, response.Body)
		}
		return response.Body.Bytes()
	}
	verify := func(body []byte, want installation.ThemeSettings) {
		t.Helper()
		var actual installation.ThemeSettings
		if err := json.Unmarshal(body, &actual); err != nil || actual != want {
			t.Fatalf("theme = %s, want %+v: %v", body, want, err)
		}
	}
	const light = `{"expected_revision":0,"theme":"light"}`
	call("GET", "", "", site, http.StatusUnauthorized)
	forbidden := call("GET", "", "Bearer execution-token", site, http.StatusForbidden)
	if !strings.Contains(string(forbidden), "browser_owner_required") || !strings.Contains(string(forbidden), "Theme settings require an owner browser session") {
		t.Fatalf("forbidden = %s", forbidden)
	}
	verify(call("GET", "", "cookie", site, http.StatusOK), installation.ThemeSettings{Theme: installation.DarkTheme})
	call("PUT", light, "cookie", "https://other.example", http.StatusForbidden)
	for _, bad := range []string{`{"expected_revision":0,"theme":"system"}`, `{"expected_revision":0,"theme":""}`, `{"theme":"light"}`, `{"expected_revision":-1,"theme":"light"}`} {
		call("PUT", bad, "cookie", site, http.StatusBadRequest)
	}
	want := installation.ThemeSettings{Theme: installation.LightTheme, Revision: 1}
	verify(call("PUT", light, "cookie", site, http.StatusOK), want)
	body := call("PUT", `{"expected_revision":0,"theme":"dark"}`, "cookie", site, http.StatusConflict)
	if !strings.Contains(string(body), "revision_conflict") || !strings.Contains(string(body), "Saved theme: light.") {
		t.Fatalf("unexpected conflict body: %s", body)
	}
	verify(call("GET", "", "cookie", site, http.StatusOK), want)
	badStyle := call("PUT", `{"expected_revision":1,"theme":"light","sandbox_name_style":"pill"}`, "cookie", site, http.StatusBadRequest)
	if !strings.Contains(string(badStyle), "invalid_sandbox_name_style") {
		t.Fatalf("invalid style response = %s", badStyle)
	}
	want.Revision = 2
	want.SandboxNameStyle = installation.SandboxNameText
	verify(call("PUT", `{"expected_revision":1,"theme":"light","sandbox_name_style":"text"}`, "cookie", site, http.StatusOK), want)
	want.Revision = 3
	want.Theme = installation.DarkTheme
	verify(call("PUT", `{"expected_revision":2,"theme":"dark"}`, "cookie", site, http.StatusOK), want)
	verify(call("GET", "", "cookie", site, http.StatusOK), want)
}
