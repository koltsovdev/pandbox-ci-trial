package httpapi

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestProjectMessengerCreateHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:write")
	const path = "/v1/conversations"
	key := map[string]string{"Idempotency-Key": "k1"}
	body := func(fields string) string {
		return `{"profile_id":"profile","profile_revision":3,"participants":[{"role":"primary","agent":{"kind":"codex","model":"gpt","effort":"high"}}],` + fields + `}`
	}
	for _, fields := range []string{
		`"messenger_scope":"project"`,
		`"repository_id":"  ","messenger_scope":"project"`,
		`"repository_id":"42","messenger":true,"messenger_scope":"project"`,
		`"repository_id":"42","messenger":null,"messenger_scope":"project"`,
		`"repository_id":"42","messenger_scope":"all"`,
		`"repository_id":"42","messenger_scope":""`,
		`"repository_id":"42","messenger_scope":null`,
		`"repository_id":"42","messenger_scope":{} `,
		`"session_id":"sandbox-9","repository_id":"42","messenger_scope":"project"`,
	} {
		w := pairCall(t, mux, http.MethodPost, path, body(fields), key)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"invalid_request"`) || fixture.created.IdempotencyKey != "" {
			t.Fatalf("create %s = %d %s, side effect %+v", fields, w.Code, w.Body.String(), fixture.created)
		}
	}
	for _, fields := range []string{`"messenger_scope":"project"`, `"messenger":false,"messenger_scope":"project"`} {
		w := pairCall(t, mux, http.MethodPost, path, body(`"repository_id":"42",`+fields), key)
		if c := fixture.created; w.Code != http.StatusAccepted || c.Messenger || c.MessengerScope != "project" || c.RepositoryID != "42" {
			t.Fatalf("create %s = %d %s, request %+v", fields, w.Code, w.Body.String(), c)
		}
	}
}

func TestMessengerChangeHTTPContract(t *testing.T) {
	f := newPairServiceFixture()
	f.messengerResult = conversation.MessengerChangeResult{Mode: session.MessengerProject, Changed: true}
	mux := conversationTestMux(t, f, "sessions:read", "sessions:write")
	const path = "/v1/conversations/p1/messenger"
	const body = `{"mode":"project","expected":"all"}`
	if w := pairCall(t, mux, http.MethodPatch, path, body, nil); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"mode":"project","changed":true}` ||
		!slices.Equal(f.messengerRequests, [][4]string{{"owner", "p1", "project", "all"}}) {
		t.Fatalf("change = %d %s, request %v", w.Code, w.Body.String(), f.messengerRequests)
	}
	for _, malformed := range []string{`{"mode":"project"}`, `{"mode":"all","expected":null}`, `{"mode":"off","expected":"all"}`, `{"mode":"unknown","expected":"project"}`} {
		if w := pairCall(t, mux, http.MethodPatch, path, malformed, nil); w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_request"`) || len(f.messengerRequests) != 1 {
			t.Fatalf("invalid request %s = %d %s", malformed, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct {
		err         error
		status      int
		code, delay string
	}{
		{&conversation.SelectionChangeRefusal{Code: "messenger_stale", Message: "The messenger position has changed"}, 409, "messenger_stale", ""},
		{&conversation.SelectionChangeRefusal{Code: "conversation_stopped", State: "stopped"}, 409, "conversation_stopped", ""},
		{conversation.ErrNotFound, 404, "not_found", ""},
		{conversation.ErrUnconfirmed, 503, "conversation_unconfirmed", "2"},
	} {
		f.messengerErr = tc.err
		if w := pairCall(t, mux, http.MethodPatch, path, body, nil); w.Code != tc.status || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) ||
			w.Header().Get("Retry-After") != tc.delay {
			t.Fatalf("%s = %d %s headers %v", tc.code, w.Code, w.Body.String(), w.Header())
		}
	}
	if w := pairCall(t, conversationTestMux(t, f, "sessions:read"), http.MethodPatch, path, body, nil); w.Code != 401 {
		t.Fatalf("read-only token = %d %s", w.Code, w.Body.String())
	}
}
