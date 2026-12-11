package httpapi

import (
	"errors"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// client_ref (docs/conversation-contract.md, Send a message): read from the
// body for every credential kind, null and "" are absent, a missing key is
// refused first, and an answer carries only the stored message's reference.
func TestConversationClientRefHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	fixture.message = conversation.Message{ID: "m1", To: conversation.Primary, State: conversation.MessageAccepted, ClientRef: "stored-reference-0001"}
	mux := conversationTestMux(t, fixture, "sessions:write", "sessions:read")
	path := "/v1/conversations/p1/messages"
	key := map[string]string{"Idempotency-Key": "key-1"}

	if w := pairCall(t, mux, "POST", path, `{"to":"primary","text":"x","client_ref":"0f8d2c1e-6b9a-4c3d"}`, nil); w.Code != 400 ||
		!strings.Contains(w.Body.String(), "idempotency_key_required") || len(fixture.sends) != 0 {
		t.Fatalf("without a key: %d %s", w.Code, w.Body.String())
	}
	w := pairCall(t, mux, "POST", path, `{"to":"primary","text":"x","client_ref":"0f8d2c1e-6b9a-4c3d"}`, key)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"client_ref":"stored-reference-0001"`) {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"to":"primary","text":"x","client_ref":null}`, `{"to":"primary","text":"x","client_ref":""}`, `{"to":"primary","text":"x"}`} {
		if w := pairCall(t, mux, "POST", path, body, key); w.Code != 202 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := pairCall(t, mux, "POST", path, `{"to":"primary","text":"x","client_ref":42}`, key); w.Code != 400 {
		t.Fatalf("a number: %d %s", w.Code, w.Body.String())
	}
	if len(fixture.sends) != 4 || fixture.sends[0].ClientRef != "0f8d2c1e-6b9a-4c3d" || fixture.sends[1].ClientRef != "" ||
		fixture.sends[2].ClientRef != "" || fixture.sends[3].ClientRef != "" {
		t.Fatalf("sends: %+v", fixture.sends)
	}
	if w := pairCall(t, mux, "GET", path+"/m1", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"client_ref":"stored-reference-0001"`) {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	// A conflict answers no message, so no reference either.
	fixture.messageErr = conversation.ErrIdempotencyConflict
	if w := pairCall(t, mux, "POST", path, `{"to":"primary","text":"x","client_ref":"other-reference-0002"}`, key); w.Code != 409 ||
		strings.Contains(w.Body.String(), "client_ref") || strings.Contains(w.Body.String(), "reference-000") {
		t.Fatalf("conflict: %d %s", w.Code, w.Body.String())
	}
	fixture.messageErr = errors.Join(conversation.ErrInvalidInput)
	if w := pairCall(t, mux, "POST", path, `{"to":"primary","text":"x","client_ref":"bad"}`, key); w.Code != 400 {
		t.Fatalf("invalid reference: %d %s", w.Code, w.Body.String())
	}
}
