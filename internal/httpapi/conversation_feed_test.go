package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestConversationFeedRoutesRequireOwnerBrowser(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{
		owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"),
			SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mattermostLinked, telegramLinked, mattermostUnavailable := true, false, false
	conversations := newPairServiceFixture()
	conversationAPI{
		service: conversations, sessions: sessionAPI{auth: authAPI{service: service}},
		mattermostLinks: func(_ context.Context, owner string) (map[string]bool, error) {
			if owner != auth.OwnerID {
				t.Fatalf("provider lookup used owner %q", owner)
			}
			if mattermostUnavailable {
				return nil, chatintegrations.ErrConversationLinksUnavailable
			}
			return map[string]bool{"p1": mattermostLinked, "other": mattermostLinked}, nil
		},
		telegramLinks: func(_ context.Context, owner string) (map[string]bool, error) {
			if owner != auth.OwnerID {
				t.Fatalf("provider lookup used owner %q", owner)
			}
			return map[string]bool{"p1": telegramLinked}, nil
		},
	}.register(mux)
	get := func(path, credential string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		switch credential {
		case "cookie":
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		case "token":
			r.Header.Set("Authorization", "Bearer ignored")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s (%s) = %d: %s", path, credential, w.Code, w.Body.String())
		}
		return w
	}
	for _, path := range []string{"/v1/sessions/s1/conversations", "/v1/conversations/p1/history", "/v1/conversations/p1/history/1/file"} {
		get(path, "", 401)
		get(path, "token", 403)
		if w := get(path, "cookie", 200); w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s is not marked no-store", path)
		}
	}
	for _, tc := range []struct {
		mattermost, telegram, unavailable, unknown bool
		want                                       string
	}{
		{true, false, false, false, "mattermost"},
		{false, true, true, false, "telegram"},
		{true, true, false, true, ""},
		{false, false, false, false, ""},
		{false, false, true, true, ""},
	} {
		mattermostLinked, telegramLinked, mattermostUnavailable = tc.mattermost, tc.telegram, tc.unavailable
		response := get("/v1/sessions/s1/conversations", "cookie", 200)
		var result struct {
			Conversations []struct {
				ID          string `json:"id"`
				Integration string `json:"integration"`
				Unknown     bool   `json:"integration_unknown"`
			} `json:"conversations"`
			Current *conversation.HistoryConversation `json:"current"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Conversations) != 1 ||
			result.Conversations[0].ID != "p1" || result.Conversations[0].Integration != tc.want || result.Conversations[0].Unknown != tc.unknown ||
			result.Current == nil || result.Current.ID != "p1" {
			t.Fatalf("integration %q: %s (%v)", tc.want, response.Body, err)
		}
	}
	if w := get("/v1/conversations/p1/history/1/file", "cookie", 200); w.Header().Get("Content-Disposition") != "attachment; filename=report.txt" || w.Body.String() != "verified content" {
		t.Fatalf("download: headers=%v, body=%q", w.Header(), w.Body.String())
	}
	for _, query := range []string{"before_seq=", "before_seq=2&before_seq=3", "after_seq=-1", "after_seq=9223372036854775808", "after_seq=%zz"} {
		get("/v1/conversations/p1/history?"+query, "cookie", 400)
	}
	get("/v1/conversations/foreign/history", "cookie", 404)
	get("/v1/conversations/p1/history/2/file", "cookie", 404)
}

func TestCurrentConversationSelectionWithRetainedLaunches(t *testing.T) {
	canonical := conversation.HistoryConversation{ID: "canonical", Status: conversation.StatusStopped, Canonical: true}
	open := conversation.HistoryConversation{ID: "reopened", Status: conversation.StatusActive}
	archived := conversation.HistoryConversation{ID: open.ID, Status: conversation.StatusStopped}

	for _, test := range []struct {
		name string
		rows []conversation.HistoryConversation
		want string
	}{
		{"active older release record", []conversation.HistoryConversation{canonical, open}, open.ID},
		{"same active record in a different order", []conversation.HistoryConversation{open, canonical}, open.ID},
		{"closed older release record", []conversation.HistoryConversation{archived, canonical}, canonical.ID},
		{"sole older release record", []conversation.HistoryConversation{archived}, archived.ID},
		{"multiple closed records without a binding", []conversation.HistoryConversation{archived, {
			ID: "other", Status: conversation.StatusStopped,
		}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var current string
			if index := canonicalConversation(test.rows); index >= 0 {
				current = test.rows[index].ID
			}
			if current != test.want {
				t.Fatalf("current = %q, want %q", current, test.want)
			}
		})
	}
}
