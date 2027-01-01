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
)

type historyFixture struct {
	view    ConversationHistoryView
	writes  int
	saveErr error
}

func (f *historyFixture) HistorySettings(context.Context) (ConversationHistoryView, error) {
	return f.view, nil
}

func (f *historyFixture) UpdateHistoryLimit(_ context.Context, revision, limit int64) (ConversationHistoryView, error) {
	if limit < f.view.Policy.MinBytes || limit > f.view.Policy.MaxBytes {
		return f.view, ErrConversationHistoryLimitInvalid
	}
	if revision != f.view.Policy.Revision {
		return f.view, ErrConversationHistoryConflict
	}
	if f.saveErr != nil {
		return f.view, f.saveErr
	}
	f.writes++
	f.view.Policy.Revision++
	f.view.Policy.LimitBytes = limit
	return f.view, nil
}

// The history limit, like the execution output storage: an owner browser
// session only (a token gets the same refusal), the CSRF check on a change,
// validation and the revision check.
func TestConversationHistorySettingsOwnerAuthenticationValidationAndCAS(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)}}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	used := int64(5 << 20)
	fixture := &historyFixture{view: ConversationHistoryView{
		Policy: ConversationHistoryPolicy{Revision: 0, LimitBytes: 1 << 30, MinBytes: 64 << 20, MaxBytes: 1 << 40},
		Usage:  ConversationHistoryUsage{State: "complete", UsedBytes: &used, Collections: []ConversationHistoryPart{{Name: "conversation_events", UsedBytes: used}}},
	}}
	mux := http.NewServeMux()
	conversationHistoryAPI{history: fixture, auth: authAPI{service: service, publicOrigin: "https://pandbox.example"}}.register(mux)
	request := func(method, body, credential, origin string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/v1/settings/conversation-history", strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		if credential == "cookie" {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			r.Header.Set("Authorization", credential)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s status=%d body=%s", method, body, w.Code, w.Body.String())
		}
		return w
	}
	const site = "https://pandbox.example"
	request("GET", "", "", site, 401)
	request("GET", "", "Bearer execution-token", site, 403)
	answer := request("GET", "", "cookie", site, 200)
	var view map[string]any
	if err := json.Unmarshal(answer.Body.Bytes(), &view); err != nil || view["policy"] == nil || view["usage"] == nil {
		t.Fatalf("answer = %s %v", answer.Body.String(), err)
	}
	code := func(w *httptest.ResponseRecorder, want string) {
		t.Helper()
		var answer struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Error.Code != want {
			t.Fatalf("error code of %s, want %s", w.Body.String(), want)
		}
	}
	for _, value := range []string{"0", "-1", "1", "67108863", "1099511627777"} {
		code(request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":`+value+`}`, "cookie", site, 400), "invalid_history_limit")
	}
	for _, value := range []string{"1.5", "\"invalid\""} {
		request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":`+value+`}`, "cookie", site, 400)
	}
	for _, body := range []string{`{"conversation_history_limit_bytes":134217728}`, `{"expected_revision":-1,"conversation_history_limit_bytes":134217728}`,
		`{"expected_revision":null,"conversation_history_limit_bytes":134217728}`, `{"expected_revision":0}`} {
		code(request("PUT", body, "cookie", site, 400), "invalid_request")
	}
	request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":134217728}`, "Bearer execution-token", site, 400)
	request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":134217728}`, "cookie", "https://evil.example", 403)
	request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":134217728}`, "cookie", site, 200)
	code(request("PUT", `{"expected_revision":0,"conversation_history_limit_bytes":268435456}`, "cookie", site, 409), "revision_conflict")
	if fixture.writes != 1 || fixture.view.Policy.LimitBytes != 128<<20 {
		t.Fatalf("writes %d, limit %d", fixture.writes, fixture.view.Policy.LimitBytes)
	}
}
