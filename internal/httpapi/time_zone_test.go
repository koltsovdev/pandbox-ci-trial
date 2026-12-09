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
	"github.com/koltsovdev/pandbox/internal/installation"
)

type timeZoneFixture struct {
	settings installation.TimeZoneSettings
	err      error
}

func (f *timeZoneFixture) LoadTimeZone(_ context.Context, owner string) (installation.TimeZoneSettings, error) {
	if owner != auth.OwnerID {
		return installation.TimeZoneSettings{}, errors.New("unexpected owner")
	}
	return f.settings, f.err
}

func (f *timeZoneFixture) SaveTimeZone(ctx context.Context, owner string, revision int64, zone string) (installation.TimeZoneSettings, error) {
	settings, err := f.LoadTimeZone(ctx, owner)
	if err != nil {
		return settings, err
	}
	if err := installation.ValidateTimeZone(zone); err != nil {
		return settings, err
	}
	if revision != settings.Revision {
		return settings, installation.ErrTimeZoneConflict
	}
	f.settings = installation.TimeZoneSettings{TimeZone: zone, Revision: revision + 1}
	return f.settings, nil
}

func TestTimeZoneSettingsRequireOwnerAndOriginAndCheckRevision(t *testing.T) {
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
	fixture := &timeZoneFixture{settings: installation.TimeZoneSettings{TimeZone: "UTC"}}
	mux := http.NewServeMux()
	timeZoneAPI{store: fixture, auth: authAPI{service: service, publicOrigin: site}}.register(mux)
	call := func(method, body, credential, origin string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/settings/time-zone", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if credential == "cookie" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		if recorder.Code != status {
			t.Fatalf("%s %s status = %d, want %d: %s", method, body, recorder.Code, status, recorder.Body)
		}
		return recorder.Body.Bytes()
	}
	expectSettings := func(body []byte, expected installation.TimeZoneSettings) {
		t.Helper()
		var actual installation.TimeZoneSettings
		if err := json.Unmarshal(body, &actual); err != nil || actual != expected {
			t.Fatalf("settings = %s, want %+v: %v", body, expected, err)
		}
	}
	expectCode := func(body []byte, code string) {
		t.Helper()
		var payload struct {
			Error struct{ Code string } `json:"error"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || payload.Error.Code != code {
			t.Fatalf("error = %s, want %s: %v", body, code, err)
		}
	}
	const save = `{"expected_revision":0,"time_zone":"Europe/Berlin"}`
	call("GET", "", "", site, http.StatusUnauthorized)
	forbidden := call("GET", "", "Bearer execution-token", site, http.StatusForbidden)
	expectCode(forbidden, "browser_owner_required")
	if !strings.Contains(string(forbidden), "Time zone settings require an owner browser session") {
		t.Fatalf("forbidden = %s", forbidden)
	}
	expectSettings(call("GET", "", "cookie", site, http.StatusOK), fixture.settings)
	call("PUT", save, "", site, http.StatusUnauthorized)
	call("PUT", save, "Bearer execution-token", site, http.StatusBadRequest)
	expectCode(call("PUT", save, "cookie", "https://other.example", http.StatusForbidden), "origin_forbidden")
	for _, zone := range []string{"", " ", "Local", "Unknown/Zone", "+02:00"} {
		body, _ := json.Marshal(map[string]any{"expected_revision": 0, "time_zone": zone})
		expectCode(call("PUT", string(body), "cookie", site, http.StatusBadRequest), "invalid_time_zone")
	}
	for _, body := range []string{`{"time_zone":"UTC"}`, `{"expected_revision":0}`, `{"expected_revision":-1,"time_zone":"UTC"}`} {
		expectCode(call("PUT", body, "cookie", site, http.StatusBadRequest), "invalid_request")
	}
	confirmed := installation.TimeZoneSettings{TimeZone: "Europe/Berlin", Revision: 1}
	expectSettings(call("PUT", save, "cookie", site, http.StatusOK), confirmed)
	conflict := call("PUT", `{"expected_revision":0,"time_zone":"UTC"}`, "cookie", site, http.StatusConflict)
	expectCode(conflict, "revision_conflict")
	if !strings.Contains(string(conflict), "Saved time zone: Europe/Berlin.") {
		t.Fatalf("conflict = %s", conflict)
	}
	expectSettings(call("GET", "", "cookie", site, http.StatusOK), confirmed)
	fixture.err = errors.New("store unavailable")
	expectCode(call("GET", "", "cookie", site, http.StatusServiceUnavailable), "time_zone_settings_unavailable")
}
