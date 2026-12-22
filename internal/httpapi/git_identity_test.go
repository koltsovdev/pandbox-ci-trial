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

type gitIdentityFixture struct {
	settings installation.GitIdentitySettings
	err      error
}

func (f *gitIdentityFixture) LoadGitIdentity(_ context.Context, owner string) (installation.GitIdentitySettings, error) {
	if owner != auth.OwnerID {
		return installation.GitIdentitySettings{}, errors.New("unexpected owner")
	}
	return f.settings, f.err
}

func (f *gitIdentityFixture) SaveGitIdentity(ctx context.Context, owner string, revision int64, name, email string) (installation.GitIdentitySettings, error) {
	settings, err := f.LoadGitIdentity(ctx, owner)
	if err != nil {
		return settings, err
	}
	identity, err := installation.NormalizeGitIdentity(name, email)
	if err != nil {
		return settings, err
	}
	if revision != settings.Revision {
		return settings, installation.ErrGitIdentityConflict
	}
	f.settings = installation.GitIdentitySettings{Name: identity.Name, Email: identity.Email, Revision: revision + 1}
	return f.settings, nil
}

func TestGitIdentitySettingsRequireOwnerAndOriginValidateAndCheckRevision(t *testing.T) {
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
	fixture := &gitIdentityFixture{}
	mux := http.NewServeMux()
	gitIdentityAPI{store: fixture, auth: authAPI{service: service, publicOrigin: site}}.register(mux)
	call := func(method, body, credential, origin string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/settings/git-identity", strings.NewReader(body))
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
	expectView := func(body []byte, name, email string, revision int64) {
		t.Helper()
		var actual gitIdentityView
		want := gitIdentityView{Name: name, Email: email, Revision: revision, Default: installation.GitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}}
		if err := json.Unmarshal(body, &actual); err != nil || actual != want {
			t.Fatalf("settings = %s, want %+v: %v", body, want, err)
		}
	}
	expectError := func(body []byte, code, message string) {
		t.Helper()
		var payload struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || payload.Error.Code != code || !strings.Contains(payload.Error.Message, message) {
			t.Fatalf("error = %s, want %s %q: %v", body, code, message, err)
		}
	}
	const save = `{"expected_revision":0,"name":"Claude Code via Pandbox","email":"bot@example.com"}`
	call("GET", "", "", site, http.StatusUnauthorized)
	expectError(call("GET", "", "Bearer execution-token", site, http.StatusForbidden), "browser_owner_required", "Git identity settings require an owner browser session")
	expectView(call("GET", "", "cookie", site, http.StatusOK), "", "", 0)
	call("PUT", save, "", site, http.StatusUnauthorized)
	call("PUT", save, "Bearer execution-token", site, http.StatusBadRequest)
	expectError(call("PUT", save, "cookie", "https://other.example", http.StatusForbidden), "origin_forbidden", "")
	for _, body := range []string{`{"name":"a","email":"a@b"}`, `{"expected_revision":0,"email":"a@b"}`, `{"expected_revision":0,"name":"a"}`, `{"expected_revision":-1,"name":"a","email":"a@b"}`} {
		expectError(call("PUT", body, "cookie", site, http.StatusBadRequest), "invalid_request", "")
	}
	expectError(call("PUT", `{"expected_revision":0,"name":"Ana","email":""}`, "cookie", site, http.StatusBadRequest), "invalid_git_identity", "Enter an email too, or clear the name to use the default.")
	expectError(call("PUT", `{"expected_revision":0,"name":"Ana","email":"ana at example"}`, "cookie", site, http.StatusBadRequest), "invalid_git_identity", "Email cannot contain spaces")
	expectView(call("PUT", save, "cookie", site, http.StatusOK), "Claude Code via Pandbox", "bot@example.com", 1)
	expectError(call("PUT", `{"expected_revision":0,"name":"","email":""}`, "cookie", site, http.StatusConflict), "revision_conflict", "Saved Git identity: Claude Code via Pandbox <bot@example.com>.")
	expectView(call("PUT", `{"expected_revision":1,"name":" ","email":""}`, "cookie", site, http.StatusOK), "", "", 2)
	expectError(call("PUT", save, "cookie", site, http.StatusConflict), "revision_conflict", "Saved Git identity: the default, Pandbox Agent <agent@pandbox.invalid>.")
	fixture.err = errors.New("store unavailable")
	expectError(call("GET", "", "cookie", site, http.StatusServiceUnavailable), "git_identity_settings_unavailable", "")
}
