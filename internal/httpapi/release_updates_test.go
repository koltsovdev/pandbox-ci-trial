package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
)

type releaseUpdateFixture struct{ settings publicrelease.Settings }

func (f *releaseUpdateFixture) Settings(context.Context, string) (publicrelease.Settings, error) {
	return f.settings, nil
}

func (f *releaseUpdateFixture) SetEnabled(_ context.Context, _ string, revision int64, enabled bool) (publicrelease.Settings, error) {
	if !f.settings.Supported {
		return publicrelease.Settings{}, publicrelease.ErrUnsupported
	}
	if revision != f.settings.Revision {
		return publicrelease.Settings{}, installation.ErrReleaseUpdatePreferenceConflict
	}
	f.settings.Revision++
	f.settings.Enabled = enabled
	f.settings.Available = nil
	return f.settings, nil
}

func TestReleaseUpdateSettingsOwnerAccessAndRevision(t *testing.T) {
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
	const origin = "https://pandbox.example"
	const hostPath = "/host/state"
	updates := &releaseUpdateFixture{settings: publicrelease.Settings{
		Supported: true, Enabled: true, InstalledVersion: "v1.9.0", Available: &publicrelease.Release{Version: "v1.10.0", Command: hostPath},
	}}
	mux := http.NewServeMux()
	registerReleaseUpdates(mux, authAPI{service: service, publicOrigin: origin}, updates, nil)
	call := func(method, body, credential, requestOrigin string, status int, contains string) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/settings/updates", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", requestOrigin)
		if credential == "cookie" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status || !strings.Contains(res.Body.String(), contains) {
			t.Fatalf("%s %s = %d %s, want %d with %q", method, body, res.Code, res.Body, status, contains)
		}
		if status == http.StatusOK && res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s cache control = %s", method, res.Header().Get("Cache-Control"))
		}
		if contains != hostPath && strings.Contains(res.Body.String(), hostPath) {
			t.Fatalf("%s leaked installation path: %s", method, res.Body)
		}
	}
	const disable = `{"expected_revision":0,"enabled":false}`
	call("GET", "", "", origin, http.StatusUnauthorized, "")
	call("GET", "", "Bearer execution-token", origin, http.StatusForbidden, "browser_owner_required")
	call("GET", "", "cookie", origin, http.StatusOK, hostPath)
	call("PUT", disable, "cookie", "https://other.example", http.StatusForbidden, "")
	call("PUT", `{"expected_revision":0}`, "cookie", origin, http.StatusBadRequest, "invalid_release_update_settings")
	call("PUT", disable, "cookie", origin, http.StatusOK, `"enabled":false,"revision":1`)
	call("PUT", disable, "cookie", origin, http.StatusConflict, "revision_conflict")
	updates.settings = publicrelease.Settings{}
	call("GET", "", "cookie", origin, http.StatusOK, `{"supported":false,"enabled":false,"revision":0}`)
	call("PUT", disable, "cookie", origin, http.StatusConflict, "release_identity_unavailable")
}
