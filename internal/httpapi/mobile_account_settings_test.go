package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

// accountSettings holds the settings of the Account page in memory. Each save
// compares the revision as the stores do; writeErr is what the write returns.
type accountSettings struct {
	mu       sync.Mutex
	writes   int
	writeErr error
	updates  publicrelease.Settings
	zone     installation.TimeZoneSettings
	recap    recap.Setting
	names    session.NameSetting
	identity installation.GitIdentitySettings
	theme    installation.ThemeSettings
}

func saveSetting[T any](s *accountSettings, stored *T, revision, expected int64, conflict error, next T) (T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var none T
	if revision != expected {
		return none, conflict
	}
	if s.writeErr != nil {
		return none, s.writeErr
	}
	s.writes++
	*stored = next
	return next, nil
}

func (s *accountSettings) Settings(context.Context, string) (publicrelease.Settings, error) {
	return s.updates, nil
}
func (s *accountSettings) SetEnabled(_ context.Context, _ string, expected int64, enabled bool) (publicrelease.Settings, error) {
	next := s.updates
	next.Enabled, next.Revision = enabled, expected+1
	return saveSetting(s, &s.updates, s.updates.Revision, expected, installation.ErrReleaseUpdatePreferenceConflict, next)
}
func (s *accountSettings) LoadTimeZone(context.Context, string) (installation.TimeZoneSettings, error) {
	return s.zone, nil
}
func (s *accountSettings) SaveTimeZone(_ context.Context, _ string, expected int64, name string) (installation.TimeZoneSettings, error) {
	if err := installation.ValidateTimeZone(name); err != nil {
		return installation.TimeZoneSettings{}, err
	}
	return saveSetting(s, &s.zone, s.zone.Revision, expected, installation.ErrTimeZoneConflict, installation.TimeZoneSettings{TimeZone: name, Revision: expected + 1})
}
func (s *accountSettings) LoadRecapDefault(context.Context, string) (recap.Setting, error) {
	return s.recap, nil
}
func (s *accountSettings) SaveRecapDefault(_ context.Context, _ string, expected int64, enabled bool) (recap.Setting, error) {
	return saveSetting(s, &s.recap, s.recap.Revision, expected, recap.ErrRevisionConflict, recap.Setting{Enabled: enabled, Revision: expected + 1})
}
func (s *accountSettings) LoadSandboxNames(context.Context, string) (session.NameSetting, error) {
	return s.names, nil
}
func (s *accountSettings) SaveSandboxNames(_ context.Context, _ string, expected int64, set string) (session.NameSetting, error) {
	if !session.KnownNameSet(set) {
		return session.NameSetting{}, session.ErrUnknownNameSet
	}
	return saveSetting(s, &s.names, s.names.Revision, expected, session.ErrNameSettingConflict, session.NameSetting{Set: set, Revision: expected + 1})
}
func (s *accountSettings) LoadGitIdentity(context.Context, string) (installation.GitIdentitySettings, error) {
	return s.identity, nil
}
func (s *accountSettings) SaveGitIdentity(_ context.Context, _ string, expected int64, name, email string) (installation.GitIdentitySettings, error) {
	identity, err := installation.NormalizeGitIdentity(name, email)
	if err != nil {
		return installation.GitIdentitySettings{}, err
	}
	return saveSetting(s, &s.identity, s.identity.Revision, expected, installation.ErrGitIdentityConflict,
		installation.GitIdentitySettings{Name: identity.Name, Email: identity.Email, Revision: expected + 1})
}
func (s *accountSettings) LoadTheme(context.Context, string) (installation.ThemeSettings, error) {
	return s.theme, nil
}
func (s *accountSettings) SaveTheme(_ context.Context, _ string, expected int64, theme installation.Theme, style installation.SandboxNameStyle) (installation.ThemeSettings, error) {
	return saveSetting(s, &s.theme, s.theme.Revision, expected, installation.ErrThemeConflict,
		installation.ThemeSettings{Theme: theme, Revision: expected + 1, SandboxNameStyle: style})
}

const closePreferencesPath = "/api/v1/auth/close-preferences"

// accountRows are the settings with the part of the answer that a change
// leaves, and a body that is refused.
var accountRows = []struct{ path, change, saved, invalid, invalidCode, unavailable string }{
	{"/v1/settings/updates", `"enabled":false`, `"enabled":false`, `"enabled":null`, "invalid_release_update_settings", "release_updates_unavailable"},
	{"/v1/settings/time-zone", `"time_zone":"Europe/Berlin"`, `"time_zone":"Europe/Berlin"`, `"time_zone":"Mars/Base"`, "invalid_time_zone", "time_zone_settings_unavailable"},
	{"/v1/settings/session-recap", `"recap_enabled":true`, `"recap_enabled":true`, `"recap_enabled":null`, "invalid_request", "session_recap_defaults_unavailable"},
	{"/v1/settings/sandbox-names", `"set":"space"`, `"set":"space"`, `"set":"private-set"`, "unknown_name_set", "sandbox_names_unavailable"},
	{"/v1/settings/git-identity", `"name":"Private Name","email":"private@example.com"`, `"name":"Private Name","email":"private@example.com"`, `"name":"Private Name","email":""`, "invalid_git_identity", "git_identity_settings_unavailable"},
	{"/v1/settings/theme", `"theme":"light","sandbox_name_style":"text"`, `"sandbox_name_style":"text"`, `"theme":"light","sandbox_name_style":"bold"`, "invalid_sandbox_name_style", "theme_settings_unavailable"},
	{closePreferencesPath, `"delete_sandbox_on_last_tab":true`, `"delete_sandbox_on_last_tab":true`, `"delete_sandbox_on_last_tab":null`, "invalid_request", "preferences_unavailable"},
}

// accountPut is a change; the last-tab choice alone has no revision.
func accountPut(path, fields string, revision string) *http.Request {
	body := "{" + fields + `,"expected_revision":` + revision + "}"
	if path == closePreferencesPath {
		body = "{" + fields + "}"
	}
	request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

// A device reads and changes the Account page as the browser does. Every
// change that was saved, or may have been, tells the devices exactly once,
// whoever made it; a refusal tells nothing.
func TestMobileAccountSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		store := &accountSettings{
			updates: publicrelease.Settings{Supported: true, Enabled: true, InstalledVersion: "v1.9.0",
				Available: &publicrelease.Release{Version: "v1.10.0", NotesURL: "https://example.com/v1.10.0", Command: "sudo update"}},
			zone: installation.TimeZoneSettings{TimeZone: "UTC"}, names: session.NameSetting{Set: "space"}, theme: installation.ThemeSettings{Theme: installation.DarkTheme},
		}
		var logs bytes.Buffer
		f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
			cfg.Workspace, cfg.Logger = manager, slog.New(slog.NewJSONHandler(&logs, nil))
			cfg.ReleaseUpdates, cfg.TimeZoneSettings, cfg.RecapDefaults = store, store, store
			cfg.SandboxNames, cfg.GitIdentitySettings, cfg.ThemeSettings = store, store, store
		})
		f.service.SetAccountNotifier(func(owner string) { manager.NotifySettings(owner, workspace.SettingsAccount) })
		token := f.signIn()
		phone, err := manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(token))
		if err != nil {
			t.Fatal(err)
		}
		defer phone.Close()
		heard := func() []string {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var ids []string
			for {
				frame, err := phone.NextFrame(ctx)
				if err != nil {
					return ids
				}
				var got deviceFrame
				if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
					ids = append(ids, got.ID)
				}
			}
		}
		heard()
		device := func(request *http.Request) *httptest.ResponseRecorder { return f.serve(withBearer(request, token)) }
		browser := func(request *http.Request) *httptest.ResponseRecorder {
			return f.serve(withBrowser(request, f.browser, true))
		}
		setWriteError := func(err error) {
			store.writeErr = err
			f.store.mu.Lock()
			f.store.ownerWriteErr = err
			f.store.mu.Unlock()
		}
		for _, row := range accountRows {
			wantHeard := func(what string, count int) {
				t.Helper()
				if got := heard(); !slices.Equal(got, slices.Repeat([]string{"account"}, count)) {
					t.Fatalf("%s: %s sent %q, want %d", row.path, what, got, count)
				}
			}
			same := func(what string) string {
				t.Helper()
				onDevice := device(httptest.NewRequest(http.MethodGet, row.path, nil))
				inBrowser := browser(httptest.NewRequest(http.MethodGet, row.path, nil))
				var phone, web map[string]any
				if json.Unmarshal(onDevice.Body.Bytes(), &phone) != nil || json.Unmarshal(inBrowser.Body.Bytes(), &web) != nil {
					t.Fatalf("%s %s = %s and %s", row.path, what, onDevice.Body, inBrowser.Body)
				}
				a, _ := json.Marshal(phone)
				b, _ := json.Marshal(web)
				if onDevice.Code != http.StatusOK || inBrowser.Code != http.StatusOK || !bytes.Equal(a, b) {
					t.Fatalf("%s %s: device = %d %s, browser = %d %s", row.path, what, onDevice.Code, a, inBrowser.Code, b)
				}
				return onDevice.Body.String()
			}
			same("at first")
			wantHeard("a read", 0)

			logs.Reset()
			saved := device(accountPut(row.path, row.change, "0"))
			if saved.Code != http.StatusOK || !strings.Contains(saved.Body.String(), row.saved) || saved.Body.String() != same("after a change") {
				t.Fatalf("%s from a device = %d %s", row.path, saved.Code, saved.Body)
			}
			wantHeard("a device's change", 1)
			if strings.Contains(strings.ToLower(logs.String()), "private") || strings.Contains(logs.String(), "Berlin") {
				t.Fatalf("%s logs the request's values: %s", row.path, &logs)
			}
			lines := changes(t, &logs)
			if len(lines) != 1 || lines[0]["action"] != "PUT "+row.path || lines[0]["device_id"] != deviceID(token) || lines[0]["resource_id"] != "" {
				t.Fatalf("%s left %v", row.path, lines)
			}
			// The same value again is a change too.
			if again := browser(accountPut(row.path, row.change, "1")); again.Code != http.StatusOK {
				t.Fatalf("%s from the browser = %d %s", row.path, again.Code, again.Body)
			}
			wantHeard("the browser's change", 1)

			wantError(t, device(accountPut(row.path, row.invalid, "2")), http.StatusBadRequest, row.invalidCode)
			wantError(t, device(accountPut(row.path, row.change+`,"extra":1`, "2")), http.StatusBadRequest, "invalid_json")
			if row.path != closePreferencesPath {
				wantError(t, device(accountPut(row.path, row.change, "1")), http.StatusConflict, "revision_conflict")
				wantError(t, browser(accountPut(row.path, row.change, "1")), http.StatusConflict, "revision_conflict")
			}
			wantHeard("a refusal", 0)

			setWriteError(errors.New("the store is closed to writes"))
			wantError(t, device(accountPut(row.path, row.change, "2")), http.StatusServiceUnavailable, row.unavailable)
			wantHeard("a write that was not attempted", 0)
			setWriteError(&writeoutcome.UnconfirmedError{Err: errors.New("the answer was lost")})
			logs.Reset()
			wantError(t, device(accountPut(row.path, row.change, "2")), http.StatusServiceUnavailable, row.unavailable)
			wantHeard("an unconfirmed write from a device", 1)
			if got := strings.Count(logs.String(), `"event":"api_operation_failed"`); got != 1 {
				t.Fatalf("%s: %d traces of the failure: %s", row.path, got, &logs)
			}
			if lines := changes(t, &logs); len(lines) != 1 || lines[0]["action"] != "PUT "+row.path || lines[0]["device_id"] != deviceID(token) || lines[0]["outcome"] != "unconfirmed" {
				t.Fatalf("%s: an unconfirmed write left %v", row.path, lines)
			}
			wantError(t, browser(accountPut(row.path, row.change, "2")), http.StatusServiceUnavailable, row.unavailable)
			wantHeard("an unconfirmed write from the browser", 1)
			setWriteError(nil)

			// A device revoked while its body is being read changes nothing.
			f.store.mu.Lock()
			writes, owner := store.writes, f.store.owner.Revision
			f.store.mu.Unlock()
			lost, revoked := f.signIn(), false
			request := accountPut(row.path, row.change, "2")
			request.Body = io.NopCloser(&endedBody{request.Body, func() {
				revoked = true
				if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(lost)); err != nil {
					t.Error(err)
				}
			}})
			wantMobile401(t, f.serve(withBearer(request, lost)), "revoked")
			if !revoked || store.writes != writes || f.store.owner.Revision != owner {
				t.Fatalf("%s: a revoked device wrote", row.path)
			}
			wantHeard("a revoked device", 0)
		}
	})
}

// A theme the browser changed after the device's read is not undone: the
// device's change of the name style is refused whole.
func TestMobileThemeKeepsTheBrowsersChange(t *testing.T) {
	store := &accountSettings{theme: installation.ThemeSettings{Theme: installation.DarkTheme, Revision: 4}}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.ThemeSettings = store })
	token := f.signIn()
	const path = "/v1/settings/theme"
	if saved := f.serve(withBrowser(accountPut(path, `"theme":"light"`, "4"), f.browser, true)); saved.Code != http.StatusOK {
		t.Fatalf("browser = %d %s", saved.Code, saved.Body)
	}
	wantError(t, f.serve(withBearer(accountPut(path, `"theme":"dark","sandbox_name_style":"text"`, "4"), token)), http.StatusConflict, "revision_conflict")
	if want := (installation.ThemeSettings{Theme: installation.LightTheme, Revision: 5}); store.theme != want {
		t.Fatalf("theme = %+v, want %+v", store.theme, want)
	}
}

// Revoking every device replaces the owner, as the last-tab choice does. When
// the revocation wins, the device's request ends instead of trying again.
func TestMobileClosePreferenceLosesToARevocation(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	heard := 0
	f.service.SetAccountNotifier(func(string) { heard++ })
	token := f.signIn()
	f.store.beforeOwnerWrite = func() {
		if err := f.service.RevokeAllMobileDevices(t.Context(), auth.OwnerID); err != nil {
			t.Error(err)
		}
	}
	wantMobile401(t, f.serve(withBearer(accountPut(closePreferencesPath, `"delete_sandbox_on_last_tab":true`, ""), token)), "revoked")
	if f.store.beforeOwnerWrite != nil || f.store.owner.DeleteSandboxOnLastTab || heard != 0 {
		t.Fatalf("saved = %t, heard = %d", f.store.owner.DeleteSandboxOnLastTab, heard)
	}
}
