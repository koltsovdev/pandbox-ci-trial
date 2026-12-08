package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type recapHTTPStore struct{ metadataHTTPStore }

func (s *recapHTTPStore) UpdateSessionRecapSetting(_ context.Context, current session.Record, enabled bool) (session.Record, error) {
	if s.record.RecapSettingRevision != current.RecapSettingRevision {
		return s.record, recap.ErrRevisionConflict
	}
	s.record.RecapEnabled = &enabled
	s.record.RecapSettingRevision++
	s.record.ViewRevision++
	return s.record, nil
}

func TestSessionRecapPatchReturnsConfirmedSetting(t *testing.T) {
	repo := &recapHTTPStore{metadataHTTPStore{record: session.Record{ID: "sandbox", OwnerID: "owner", LaunchMode: session.LaunchHeadless,
		Status: session.StateReady, Title: "Release checks", Recap: &recap.Record{Summary: "Previous summary"}}}}
	service, err := session.NewService(repo, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, scope, body, outcome string
		status                     int
		enabled                    bool
		revision                   int64
	}{
		{"read scope", "sessions:read", `{"recap_enabled":false,"expected_revision":0}`, "", http.StatusUnauthorized, false, 0},
		{"missing revision", "sessions:write", `{"recap_enabled":false}`, "invalid_patch", http.StatusBadRequest, false, 0},
		{"turn off", "sessions:write", `{"recap_enabled":false,"expected_revision":0}`, "disabled", http.StatusOK, false, 1},
		{"stale toggle", "sessions:write", `{"recap_enabled":true,"expected_revision":0}`, "revision_conflict", http.StatusConflict, false, 1},
		{"turn on", "sessions:write", `{"recap_enabled":true,"expected_revision":1}`, "enabled", http.StatusOK, true, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity, err := auth.NewService(&metadataTokenStore{scopes: []string{test.scope}})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			sessionAPI{service: service, auth: authAPI{service: identity}}.register(mux)
			request := httptest.NewRequest(http.MethodPatch, "/v1/sessions/sandbox", strings.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			var logs bytes.Buffer
			requestLogging(slog.New(slog.NewJSONHandler(&logs, nil)), mux).ServeHTTP(response, request)
			outcome := ""
			for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
				var entry struct{ Event, Outcome string }
				if json.Unmarshal(line, &entry) == nil && entry.Event == "session_recap_setting" {
					outcome = entry.Outcome
				}
			}
			if outcome != test.outcome || strings.Contains(logs.String(), "fixture-token") || strings.Contains(logs.String(), "Previous summary") {
				t.Fatalf("recap audit outcome %q, want %q: %s", outcome, test.outcome, &logs)
			}
			if response.Code != test.status {
				t.Fatalf("status %d, want %d: %s", response.Code, test.status, response.Body)
			}
			if test.status != http.StatusOK && test.status != http.StatusConflict {
				return
			}
			var value struct{ Session session.Record }
			if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil || value.Session.ID != "sandbox" || value.Session.Title != "Release checks" ||
				recap.Enabled(value.Session.RecapEnabled) != test.enabled || (value.Session.Recap != nil) != test.enabled ||
				value.Session.RecapSettingRevision != test.revision {
				t.Fatalf("unexpected confirmed setting: %s (%v)", response.Body, err)
			}
		})
	}
}

type terminalRecapHTTPStore struct {
	terminal.Repository
	record terminal.Record
}

func (s *terminalRecapHTTPStore) TerminalByID(context.Context, string) (terminal.Record, error) {
	return s.record, nil
}

func (s *terminalRecapHTTPStore) ListTerminals(context.Context, string) ([]terminal.Record, error) {
	return []terminal.Record{s.record}, nil
}

func (s *terminalRecapHTTPStore) UpdateTerminalRecapSetting(_ context.Context, current terminal.Record, enabled bool) (terminal.Record, error) {
	if s.record.RecapSettingRevision != current.RecapSettingRevision {
		return s.record, recap.ErrRevisionConflict
	}
	s.record.RecapEnabled = &enabled
	s.record.RecapSettingRevision++
	s.record.RecapRevision++
	return s.record, nil
}

func TestTerminalRESTHidesDisabledRecap(t *testing.T) {
	summary := &recap.Record{Summary: "Retained terminal summary"}
	repo := &terminalRecapHTTPStore{record: terminal.Record{
		ID: "tab", OwnerID: "owner", SessionID: "session", LaunchKind: "codex", State: terminal.StateRunning, Recap: summary,
	}}
	sessions, err := session.NewService(&terminalControlSessionStore{}, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := terminal.NewService(t.Context(), repo, sessions, &openOutcomeRuntime{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	identity, err := auth.NewService(&metadataTokenStore{scopes: []string{"terminals:read", "terminals:write"}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	terminalAPI{service: service, sessions: sessionAPI{auth: authAPI{service: identity}}}.register(mux)
	for _, test := range []struct {
		name, method, path, body string
		status                   int
		visible                  bool
	}{
		{"legacy on", http.MethodGet, "/v1/terminals/tab", "", http.StatusOK, true},
		{"turn off", http.MethodPatch, "/v1/terminals/tab", `{"recap_enabled":false,"expected_revision":0}`, http.StatusOK, false},
		{"get off", http.MethodGet, "/v1/terminals/tab", "", http.StatusOK, false},
		{"list off", http.MethodGet, "/v1/sessions/session/terminals", "", http.StatusOK, false},
		{"stale toggle", http.MethodPatch, "/v1/terminals/tab", `{"recap_enabled":true,"expected_revision":0}`, http.StatusConflict, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status %d, want %d: %s", response.Code, test.status, response.Body)
			}
			var value struct {
				Terminal  terminal.Record
				Terminals []terminal.Record
			}
			if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
				t.Fatal(err)
			}
			tab := value.Terminal
			if len(value.Terminals) == 1 {
				tab = value.Terminals[0]
			}
			if tab.ID != "tab" || recap.Enabled(tab.RecapEnabled) != test.visible ||
				strings.Contains(response.Body.String(), `"recap":`) != test.visible {
				t.Fatalf("wrong recap projection: %s", response.Body)
			}
			if test.visible && (tab.Recap == nil || tab.Recap.Summary != summary.Summary) {
				t.Fatalf("missing legacy recap: %s", response.Body)
			}
		})
	}
	if repo.record.Recap != summary || repo.record.RecapSettingRevision != 1 {
		t.Fatalf("the visibility change must leave the stored summary in place: %+v", repo.record)
	}
}
