package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// feedBrowserAuth accepts the owner's browser session "browser-secret".
func feedBrowserAuth(t *testing.T) *auth.Service {
	t.Helper()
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
	return service
}

func TestConversationFeedRoutesRequireOwnerBrowser(t *testing.T) {
	service := feedBrowserAuth(t)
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

// webOnlyFileHistory stores one file that was admitted without a chat.
type webOnlyFileHistory struct {
	conversation.Repository
	event conversation.Event
}

func (h webOnlyFileHistory) HistorySession(_ context.Context, ownerID, id string) (string, error) {
	if ownerID != auth.OwnerID || id != h.event.ConversationID {
		return "", conversation.ErrNotFound
	}
	return h.event.FileExport.SessionID, nil
}

func (h webOnlyFileHistory) ConversationHistoryWindow(_ context.Context, _ string, query conversation.HistoryQuery) (conversation.HistoryWindow, error) {
	window := conversation.HistoryWindow{PublishedThrough: h.event.Seq}
	if query.After != nil && *query.After == h.event.Seq-1 {
		window.Events = []conversation.Event{h.event}
	}
	return window, nil
}

// savedCopies serves only copies by "owner/sandbox/name": the source of the
// export was overwritten.
type savedCopies map[string]string

func (savedCopies) ReadWorkspaceFile(context.Context, string, string, string, string, int64) ([]byte, error) {
	return []byte("later"), nil
}

func (savedCopies) UploadFile(context.Context, string, string, string, []byte) (string, error) {
	return "", errors.New("a download saved a file")
}

func (c savedCopies) ReadFile(_ context.Context, ownerID, sessionID, name string) ([]byte, error) {
	content, ok := c[ownerID+"/"+sessionID+"/"+name]
	if !ok {
		return nil, appRuntime.ErrFileNotFound
	}
	return []byte(content), nil
}

func TestConversationFileWithoutAChatIsDownloaded(t *testing.T) {
	const content = "image"
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	copyKey := auth.OwnerID + "/sandbox/export-" + digest
	copies := savedCopies{copyKey: content}
	conversations := conversation.NewService(webOnlyFileHistory{event: conversation.Event{
		ConversationID: "room", Seq: 7, Type: conversation.EventAgentFileExport, Role: conversation.Primary,
		Data: map[string]any{"name": "shot.png", "size": int32(len(content))},
		FileExport: &conversation.FileExportRef{SessionID: "sandbox", RuntimeIncarnation: "live",
			RelativePath: "repo/shot.png", SHA256: digest},
	}}, nil, nil, nil)
	defer conversations.Close()
	conversations.SetChatFileExports(copies, nil)
	mux := http.NewServeMux()
	conversationAPI{service: conversations, sessions: sessionAPI{auth: authAPI{service: feedBrowserAuth(t)}}}.register(mux)
	get := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/conversations/room/history/7/file", nil)
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := get(); w.Code != http.StatusOK || w.Body.String() != content ||
		w.Header().Get("Content-Disposition") != "attachment; filename=shot.png" {
		t.Fatalf("download = %d, headers=%v, body=%q", w.Code, w.Header(), w.Body.String())
	}
	copies[copyKey] = "other"
	if w := get(); w.Code != http.StatusNotFound {
		t.Fatalf("changed copy = %d: %s", w.Code, w.Body.String())
	}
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

func TestHistoryPageObservation(t *testing.T) {
	zero, cursor := uint64(0), uint64(42)
	for _, tc := range []struct {
		before, after *uint64
		direction     string
	}{{nil, nil, "initial"}, {&cursor, nil, "older"}, {nil, &zero, "newer"}} {
		page := conversation.HistoryPage{Floor: 7, HasMore: true, Events: []json.RawMessage{json.RawMessage(`{"text":"PRIVATE"}`)},
			Observation: conversation.HistoryObservation{SessionID: "sandbox", FirstSeq: 8, LastSeq: 8}}
		got := map[string]any{}
		for _, attr := range historyPageAttrs("conversation", tc.before, tc.after, page) {
			got[attr.Key] = attr.Value.Any()
		}
		if got["history_direction"] != tc.direction || got["history_floor"] != uint64(7) || got["history_floor_reason"] != nil ||
			got["history_events"] != int64(1) || got["history_has_more"] != true || got["sandbox_id"] != "sandbox" ||
			got["conversation_id"] != "conversation" || (tc.before != nil && got["history_before"] != cursor) {
			t.Fatalf("unexpected metadata: %v", got)
		}
		raw, err := json.Marshal(got)
		if err != nil || bytes.Contains(raw, []byte("PRIVATE")) {
			t.Fatalf("invalid observation or leaked content: %v", err)
		}
	}
}

type historyPageService struct {
	*pairServiceFixture
	page conversation.HistoryPage
	err  error
}

func (s *historyPageService) History(context.Context, string, string, conversation.HistoryQuery) (conversation.HistoryPage, error) {
	return s.page, s.err
}

// The handler logs one registered record for each served page and nothing
// for a rejected cursor or a failed read. The record never holds content.
func TestHistoryHandlerLogsServedPagesWithRegisteredFields(t *testing.T) {
	registry, err := observability.GELFFieldTypes()
	if err != nil {
		t.Fatal(err)
	}
	page := conversation.HistoryPage{Floor: 7, HasMore: true, Events: []json.RawMessage{json.RawMessage(`{"text":"PRIVATE"}`)},
		Observation: conversation.HistoryObservation{SessionID: "sandbox", FirstSeq: 8, LastSeq: 8, ContinuationSeq: 8, ContinuationKind: "text"}}
	service := &historyPageService{pairServiceFixture: newPairServiceFixture(), page: page}
	api := conversationAPI{service: service}
	serve := func(query string) (int, []map[string]any) {
		t.Helper()
		var logs bytes.Buffer
		r := httptest.NewRequest("GET", "/v1/conversations/conversation/history"+query, nil)
		r.SetPathValue("id", "conversation")
		r = r.WithContext(context.WithValue(r.Context(), loggerContextKey{}, slog.New(slog.NewJSONHandler(&logs, nil))))
		w := httptest.NewRecorder()
		api.history(w, r, "owner")
		if strings.Contains(logs.String(), "PRIVATE") {
			t.Fatalf("history content reached the log: %s", logs.String())
		}
		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record map[string]any
			if line != "" && json.Unmarshal([]byte(line), &record) == nil && record["event"] == "conversation_history_page" {
				records = append(records, record)
			}
		}
		return w.Code, records
	}
	fields := []string{"event", "conversation_id", "sandbox_id", "session_id", "history_direction", "history_before", "history_after",
		"history_floor", "history_has_more", "history_events", "history_first_seq", "history_last_seq",
		"history_continuation_seq", "history_continuation_kind"}
	for _, tc := range []struct{ query, direction string }{{"", "initial"}, {"?before_seq=42", "older"}, {"?after_seq=0", "newer"}} {
		code, records := serve(tc.query)
		if code != http.StatusOK || len(records) != 1 {
			t.Fatalf("%q: status=%d records=%v", tc.query, code, records)
		}
		record := records[0]
		for _, key := range []string{"time", "level", "msg"} {
			delete(record, key)
		}
		if len(record) != len(fields) {
			t.Errorf("%q: fields %v, want %v", tc.query, record, fields)
		}
		for _, key := range fields {
			value, ok := record[key]
			if !ok || !observability.GELFValueMatches(registry["_"+key], value) {
				t.Errorf("%q: field %s=%v (%T) is missing or does not match the GELF registry", tc.query, key, value, value)
			}
		}
		if record["history_direction"] != tc.direction || record["conversation_id"] != "conversation" || record["sandbox_id"] != "sandbox" ||
			record["history_events"] != float64(1) || record["history_floor"] != float64(7) || record["history_continuation_kind"] != "text" {
			t.Errorf("%q: unexpected record %v", tc.query, record)
		}
	}
	if code, records := serve("?before_seq=x"); code != http.StatusBadRequest || len(records) != 0 {
		t.Fatalf("invalid cursor: status=%d records=%v", code, records)
	}
	service.err = conversation.ErrNotFound
	if code, records := serve(""); code != http.StatusNotFound || len(records) != 0 {
		t.Fatalf("failed read: status=%d records=%v", code, records)
	}
}
