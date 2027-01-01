package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/session"
)

// changes returns the journal lines written since the last call.
func changes(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var found []map[string]any
	for line := range strings.Lines(logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["event"] == "mobile_change" {
			found = append(found, record)
		}
	}
	logs.Reset()
	return found
}

// Every change a device makes leaves one line with the device, the route and
// the object; a refusal, a read and a browser's change leave none.
func TestMobileChangesAreJournaled(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Sessions, cfg.Profiles, cfg.Logger = sessions, newEditableProfiles(), slog.New(slog.NewJSONHandler(&logs, nil))
	})
	token := f.signIn()
	for _, tc := range profileWrites {
		logs.Reset()
		done := f.serve(withBearer(profileWrite(tc.method, tc.path, tc.body, "live", "1"), token))
		if done.Code != tc.status {
			t.Fatalf("%s = %d %s", tc.action, done.Code, done.Body.String())
		}
		if strings.Contains(logs.String(), "Backend") || strings.Contains(logs.String(), "1.26.0") {
			t.Fatalf("%s logs the request's values: %s", tc.action, logs.String())
		}
		id := "live"
		if tc.action == "create" {
			var answer struct{ Profile struct{ ID string } }
			_ = json.Unmarshal(done.Body.Bytes(), &answer)
			id = answer.Profile.ID
		}
		lines := changes(t, &logs)
		if len(lines) != 1 || id == "" || lines[0]["device_id"] != deviceID(token) || lines[0]["resource_type"] != "environment-profiles" ||
			lines[0]["resource_id"] != id || lines[0]["action"] != tc.method+" "+strings.ReplaceAll(tc.path, "%ID%", "{id}") {
			t.Fatalf("%s left %v", tc.action, lines)
		}

		f.serve(withBearer(profileWrite(tc.method, tc.path, "{}", "foreign", "7"), token))
		f.serve(withBrowser(profileWrite(tc.method, tc.path, tc.body, "live", "1"), f.browser, true))
		if lines := changes(t, &logs); len(lines) != 0 {
			t.Fatalf("%s: a refusal or a browser left %v", tc.action, lines)
		}
	}
	f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/sessions", nil), token))
	if lines := changes(t, &logs); len(lines) != 0 {
		t.Fatalf("a read left %v", lines)
	}
}

// A failure of Pandbox may hide a saved change, so it leaves a line that says
// so. A saved change has no outcome, a refusal no line.
func TestMobileJournalTellsAnUnconfirmedChange(t *testing.T) {
	const pattern = "PUT /v1/environment-profiles/{id}"
	for status, want := range map[int]string{
		0: "saved", 200: "saved", 202: "saved", 204: "saved",
		304: "", 400: "", 401: "", 403: "", 404: "", 409: "", 429: "",
		500: "unconfirmed", 502: "unconfirmed", 503: "unconfirmed", 504: "unconfirmed",
	} {
		var logs bytes.Buffer
		r := httptest.NewRequest(http.MethodPut, "/v1/environment-profiles/live", nil)
		r = r.WithContext(context.WithValue(r.Context(), loggerContextKey{}, slog.New(slog.NewJSONHandler(&logs, nil))))
		journal := &mobileJournal{ResponseWriter: httptest.NewRecorder()}
		if status != 0 {
			journal.WriteHeader(status)
		}
		journal.record(r, pattern, &auth.MobileDevice{ID: "phone"})
		got := ""
		if lines := changes(t, &logs); len(lines) == 1 && lines[0]["device_id"] == "phone" && lines[0]["resource_id"] == "live" {
			if got = "saved"; lines[0]["outcome"] != nil {
				got = lines[0]["outcome"].(string)
			}
		}
		if got != want {
			t.Errorf("%d left %q, want %q", status, got, want)
		}
	}
}

func TestMobileJournalNamesTheObject(t *testing.T) {
	for _, tc := range []struct{ pattern, path, kind, id string }{
		{"PUT /v1/sessions/{id}/files/{name}", "/v1/sessions/s1/files/private.txt", "sessions", "s1"},
		{"POST /v1/conversations/{id}/questions/{number}/answer", "/v1/conversations/c1/questions/4/answer", "conversations", "c1"},
		{"POST /v1/components/{kind}/{id}/versions/refresh", "/v1/components/tools/go/versions/refresh", "components", "tools/go"},
		{"DELETE /api/v1/integrations/{kind}", "/api/v1/integrations/codex", "integrations", "codex"},
		{"PUT /v1/settings/integration-icons/{service}", "/v1/settings/integration-icons/owner", "settings", "owner"},
		{"PUT /v1/settings/view", "/v1/settings/view", "settings", ""},
		{"PUT /v1/settings/updates", "/v1/settings/updates", "settings", ""},
		{"PUT /api/v1/auth/close-preferences", "/api/v1/auth/close-preferences", "auth", ""},
		{"POST " + mobileLogoutPath, mobileLogoutPath, "mobile", ""},
	} {
		if kind, id := journaledObject(tc.pattern, tc.path); kind != tc.kind || id != tc.id {
			t.Errorf("%s = %q %q, want %q %q", tc.pattern, kind, id, tc.kind, tc.id)
		}
	}
	// No open route escapes the journal but the reads and the commands that
	// change nothing.
	commands := []string{"POST /api/v1/voice/transcriptions", "POST /api/v1/integrations/codex/check", "POST /api/v1/integrations/claude/check", "PUT /v1/conversations/{id}/read"}
	for _, pattern := range commands {
		if !slices.Contains(mobileOpenRoutes, pattern) {
			t.Errorf("%s is not open to a device", pattern)
		}
	}
	for _, pattern := range mobileOpenRoutes {
		if want := !strings.HasPrefix(pattern, "GET ") && !slices.Contains(commands, pattern); journaledRoute(pattern) != want {
			t.Errorf("%s journaled = %t", pattern, !want)
		}
	}
}
