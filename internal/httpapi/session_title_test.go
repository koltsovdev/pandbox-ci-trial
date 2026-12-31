package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/session"
)

type titleHTTPStore struct{ recapHTTPStore }

func (s *titleHTTPStore) UpdateSessionTitle(_ context.Context, owner, id, title string) (session.Record, error) {
	if s.record.OwnerID != owner || s.record.ID != id {
		return session.Record{}, session.ErrNotFound
	}
	if !s.record.IsHeadless() || s.record.Status != session.StateReady {
		return session.Record{}, session.ErrInvalidInput
	}
	s.record.Title = title
	s.record.ViewRevision++
	return s.record, nil
}

func TestSessionTitlePatchUsesOwnerWriteScopeAndKeepsRecap(t *testing.T) {
	enabled := true
	repo := &titleHTTPStore{recapHTTPStore{metadataHTTPStore{record: session.Record{
		ID: "sandbox", OwnerID: "owner", LaunchMode: session.LaunchHeadless, Status: session.StateReady,
		RecapEnabled: &enabled, RecapSettingRevision: 2, ViewRevision: 8,
	}}}}
	service, err := session.NewService(repo, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("🚀", 80)
	for _, tc := range []struct {
		name, scope, id, body string
		status                int
	}{
		{"read scope", "sessions:read", "sandbox", `{"title":"Denied"}`, http.StatusUnauthorized},
		{"empty", "sessions:write", "sandbox", `{"title":"   "}`, http.StatusBadRequest},
		{"too long", "sessions:write", "sandbox", `{"title":"` + title + `x"}`, http.StatusBadRequest},
		{"mixed variant", "sessions:write", "sandbox", `{"title":"Denied","recap_enabled":null}`, http.StatusBadRequest},
		{"null title", "sessions:write", "sandbox", `{"title":null}`, http.StatusBadRequest},
		{"unknown key", "sessions:write", "sandbox", `{"title":"Denied","status":"deleting"}`, http.StatusBadRequest},
		{"unknown target", "sessions:write", "other", `{"title":"Denied"}`, http.StatusNotFound},
		{"valid title", "sessions:write", "sandbox", `{"title":"  ` + title + `  "}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := auth.NewService(&metadataTokenStore{scopes: []string{tc.scope}})
			if err != nil {
				t.Fatal(err)
			}
			api := sessionAPI{service: service, auth: authAPI{service: identity, publicOrigin: "https://pandbox.example"}}
			mux := http.NewServeMux()
			api.register(mux)
			request := httptest.NewRequest(http.MethodPatch, "/v1/sessions/"+tc.id, strings.NewReader(tc.body))
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", response.Code, tc.status, response.Body)
			}
			if tc.status != http.StatusOK {
				if repo.record.Title != "" || repo.record.ViewRevision != 8 {
					t.Fatalf("rejected write changed the record: %+v", repo.record)
				}
				return
			}
			var value struct{ Session session.Record }
			if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil || value.Session.Title != title || value.Session.DisplayTitle != title ||
				value.Session.ViewRevision != 9 || value.Session.RecapSettingRevision != 2 ||
				value.Session.RecapEnabled == nil || !*value.Session.RecapEnabled {
				t.Fatalf("incorrect title acknowledgement: %s (%v)", response.Body, err)
			}

			// The protected handler must reject an untrusted browser origin before any title write.
			untrusted := httptest.NewRequest(http.MethodPatch, "/v1/sessions/sandbox", strings.NewReader(`{"title":"Denied"}`))
			untrusted.SetPathValue("id", "sandbox")
			untrusted.Header.Set("Origin", "https://untrusted.example")
			untrusted.Header.Set("Content-Type", "application/json")
			rejected := httptest.NewRecorder()
			api.updateSession(rejected, untrusted, "owner")
			if rejected.Code != http.StatusForbidden || repo.record.Title != title {
				t.Fatalf("untrusted origin response: %d %s", rejected.Code, rejected.Body)
			}
		})
	}
}

// ackLossTitleStore commits or refuses a title write and then loses its
// answer, as a Mongo write whose acknowledgement does not arrive.
type ackLossTitleStore struct {
	titleHTTPStore
	commit, newer  bool
	failReadsAfter bool
	// revert is a newer rename back to the title before; vanish loses the
	// session from the read back.
	revert, vanish bool
}

func (s *ackLossTitleStore) SessionByID(ctx context.Context, id string) (session.Record, error) {
	if s.vanish && s.record.Title != "Before" {
		return session.Record{}, session.ErrNotFound
	}
	return s.titleHTTPStore.SessionByID(ctx, id)
}

func (s *ackLossTitleStore) UpdateSessionTitle(ctx context.Context, owner, id, title string) (session.Record, error) {
	if s.commit {
		if _, err := s.titleHTTPStore.UpdateSessionTitle(ctx, owner, id, title); err != nil {
			return session.Record{}, err
		}
	}
	if s.newer {
		s.record.Title = "Newer rename"
		s.record.ViewRevision++
	}
	if s.revert {
		s.record.Title = "Before"
		s.record.ViewRevision++
	}
	if s.failReadsAfter {
		s.readFailures = 1
	}
	return session.Record{}, errors.New("connection reset before the write acknowledgement")
}

func TestSessionRenameSettlesALostAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		store                        ackLossTitleStore
		status                       int
		code, title, outcome, stored string
	}{
		{"committed", ackLossTitleStore{commit: true}, http.StatusOK, "", "Release checks", "renamed", "Release checks"},
		{"newer rename won", ackLossTitleStore{commit: true, newer: true}, http.StatusConflict, "session_rename_superseded", "Newer rename", "superseded", "Newer rename"},
		{"not committed", ackLossTitleStore{}, http.StatusServiceUnavailable, "session_rename_unavailable", "", "unavailable", "Before"},
		{"read back unavailable", ackLossTitleStore{commit: true, failReadsAfter: true}, http.StatusServiceUnavailable, "session_rename_unavailable", "", "unavailable", "Release checks"},
		// A missing session after an unconfirmed write is not a definite 404.
		{"read back not found", ackLossTitleStore{commit: true, vanish: true}, http.StatusServiceUnavailable, "session_rename_unavailable", "", "unavailable", "Release checks"},
		// Indistinguishable from an unapplied write, so unconfirmed, not failed.
		{"newer rename back to the title before", ackLossTitleStore{commit: true, revert: true}, http.StatusServiceUnavailable, "session_rename_unavailable", "", "unavailable", "Before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &tc.store
			repo.record = session.Record{ID: "sandbox", OwnerID: "owner", LaunchMode: session.LaunchHeadless, Status: session.StateReady, Title: "Before", ViewRevision: 3}
			service, err := session.NewService(repo, &unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
			if err != nil {
				t.Fatal(err)
			}
			identity, err := auth.NewService(&metadataTokenStore{scopes: []string{"sessions:write"}})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			sessionAPI{service: service, auth: authAPI{service: identity}}.register(mux)
			request := httptest.NewRequest(http.MethodPatch, "/v1/sessions/sandbox", strings.NewReader(`{"title":"Release checks"}`))
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			var logs bytes.Buffer
			requestLogging(slog.New(slog.NewJSONHandler(&logs, nil)), mux).ServeHTTP(response, request)
			if response.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", response.Code, tc.status, response.Body)
			}
			var value struct {
				Error   struct{ Code, Message string }
				Session session.Record
			}
			if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil || value.Error.Code != tc.code || value.Session.Title != tc.title {
				t.Fatalf("answer %s (%v), want code %q and title %q", response.Body, err, tc.code, tc.title)
			}
			if tc.status == http.StatusServiceUnavailable && value.Error.Message != "The rename could not be confirmed" {
				t.Fatalf("unconfirmed rename message %q", value.Error.Message)
			}
			if repo.record.Title != tc.stored {
				t.Fatalf("stored title %q, want %q", repo.record.Title, tc.stored)
			}
			events := map[string]string{}
			for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
				var entry struct{ Event, Outcome string }
				if json.Unmarshal(line, &entry) == nil && entry.Event != "" {
					events[entry.Event] = entry.Outcome
				}
			}
			if events["session_rename"] != tc.outcome || events["session_recap_setting"] != "" || strings.Contains(logs.String(), "Release checks") {
				t.Fatalf("audit events %v, want session_rename=%s only and no title: %s", events, tc.outcome, &logs)
			}
		})
	}
}

type renameProbe struct {
	titleHTTPStore
	reads, writes int
}

func (s *renameProbe) SessionByID(ctx context.Context, id string) (session.Record, error) {
	s.reads++
	return s.titleHTTPStore.SessionByID(ctx, id)
}

func (s *renameProbe) UpdateSessionTitle(ctx context.Context, owner, id, title string) (session.Record, error) {
	s.writes++
	return s.titleHTTPStore.UpdateSessionTitle(ctx, owner, id, title)
}

func TestDeviceSessionPatchRechecksDeviceBeforeRename(t *testing.T) {
	for _, reason := range []string{"revoked", "unavailable"} {
		t.Run(reason, func(t *testing.T) {
			f := newMobileHTTPFixture(t, true, nil)
			token := f.signIn()
			repo := &renameProbe{}
			repo.record = session.Record{ID: "s1", OwnerID: auth.OwnerID, LaunchMode: session.LaunchHeadless,
				Status: session.StateReady, Title: "Before", ViewRevision: 3}
			handler := mobileSessionHandlerOver(t, f, repo, nil, nil)
			req := withBearer(jsonRequest(http.MethodPatch, "/v1/sessions/s1", map[string]string{"title": "After"}), token)
			req.Body = &changedDeviceBody{req.Body, func() {
				if reason == "revoked" {
					if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
						t.Fatal(err)
					}
					return
				}
				f.store.mu.Lock()
				f.store.deviceReadErr = errors.New("store down")
				f.store.mu.Unlock()
			}}
			var logs bytes.Buffer
			response := serveWith(requestLogging(slog.New(slog.NewJSONHandler(&logs, nil)), handler), req)
			if reason == "revoked" {
				wantMobile401(t, response, "revoked")
			} else {
				wantError(t, response, http.StatusServiceUnavailable, "dependency_unavailable")
			}
			if repo.reads != 0 || repo.writes != 0 || repo.record.Title != "Before" || repo.record.ViewRevision != 3 {
				t.Fatalf("refused rename: %d reads, %d writes, title %q, revision %d", repo.reads, repo.writes, repo.record.Title, repo.record.ViewRevision)
			}
			var outcomes []string
			for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
				var entry struct{ Event, Outcome string }
				if json.Unmarshal(line, &entry) == nil && entry.Event == "session_rename" {
					outcomes = append(outcomes, entry.Outcome)
				}
			}
			if len(outcomes) != 1 || outcomes[0] != "device_refused" {
				t.Fatalf("rename audit outcomes = %v, want [device_refused]", outcomes)
			}
		})
	}
}

func TestDeviceSessionPatchOnlyRenamesAndReturnsTheDeviceView(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	repo := &ackLossTitleStore{commit: true}
	repo.record = secretSession()
	repo.record.LaunchMode = session.LaunchHeadless
	repo.record.Lifecycle.LastDeleteResult = &session.DeleteResult{
		OperationID: "previous", Outcome: "rejected", Reason: "workspace_not_clean",
		Report: &session.CloseReport{ModifiedFiles: []string{"private/notes.txt"}},
	}
	handler := mobileSessionHandlerOver(t, f, repo, nil, nil)
	patch := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, "/v1/sessions/s1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return serveWith(handler, withBearer(r, token))
	}
	for _, body := range []string{`{"recap_enabled":true,"expected_revision":0}`, `{"title":"X","recap_enabled":null}`, `{"title":"X","other":1}`, `{"Title":"X"}`, `{}`} {
		wantError(t, patch(body), 400, "invalid_request")
	}
	if repo.record.ViewRevision != 0 || repo.record.RecapSettingRevision != 0 {
		t.Fatal("invalid patch changed the session")
	}
	for _, tc := range []struct {
		status         int
		request, title string
	}{{200, "First", "First"}, {409, "Second", "Newer rename"}} {
		repo.newer = tc.status == 409
		res := patch(`{"title":"` + tc.request + `"}`)
		if tc.status == 409 {
			wantError(t, res, 409, "session_rename_superseded")
		}
		var out struct{ Session map[string]any }
		if res.Code != tc.status || json.Unmarshal(res.Body.Bytes(), &out) != nil || out.Session["title"] != tc.title || out.Session["can_rename"] != true || strings.Contains(res.Body.String(), mobileSecret) {
			t.Fatalf("rename = %d %s", res.Code, res.Body)
		}
		last, ok := out.Session["last_deletion_result"].(map[string]any)
		if !ok || last["operation_id"] != "previous" || last["close_check"] != nil || strings.Contains(res.Body.String(), "private/notes.txt") {
			t.Fatalf("expected only the deletion summary on rename: %s", res.Body)
		}
	}
}
