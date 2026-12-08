package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestParticipantSelectionHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:read", "sessions:write")
	path := "/v1/conversations/p1/participants/peer/selection"
	body := `{"model":"gpt-6.2-astra","effort":"xhigh","expected":{"model":"gpt-6.2-sol","effort":"high"}}`
	fixture.selectionResult = conversation.SelectionChangeResult{Selection: conversation.ModelEffort{Model: "gpt-6.2-astra", Effort: "xhigh"}, Changed: true}
	w := pairCall(t, mux, http.MethodPatch, path, body, nil)
	var result conversation.SelectionChangeResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result != fixture.selectionResult {
		t.Fatalf("change = %d %s", w.Code, w.Body.String())
	}
	if len(fixture.selectionRequests) != 1 || fixture.selectionRequests[0] != (conversation.SelectionChangeRequest{OwnerID: "owner", ConversationID: "p1", Role: conversation.Peer,
		Model: "gpt-6.2-astra", Effort: "xhigh", Expected: conversation.ModelEffort{Model: "gpt-6.2-sol", Effort: "high"}}) {
		t.Fatalf("requests = %+v", fixture.selectionRequests)
	}
	for _, expected := range []string{`null`, `{}`, `{"model":"gpt-6.2-sol"}`, `{"model":null,"effort":"high"}`} {
		w = pairCall(t, mux, http.MethodPatch, path, `{"model":"gpt-6.2-astra","effort":"xhigh","expected":`+expected+`}`, nil)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_request"`) || len(fixture.selectionRequests) != 1 {
			t.Fatalf("missing expected values = %d %s", w.Code, w.Body.String())
		}
	}
	for _, unsupported := range []string{`"kind":"claude"`, `"service_tier":"fast"`} {
		w = pairCall(t, mux, http.MethodPatch, path, strings.TrimSuffix(body, "}")+","+unsupported+"}", nil)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"selection_unsupported"`) || len(fixture.selectionRequests) != 1 {
			t.Fatalf("unsupported field = %d %s", w.Code, w.Body.String())
		}
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
		delay  string
	}{
		{&conversation.SelectionChangeRefusal{Code: "participant_turn_running", Message: "running", State: "working"}, 409, "participant_turn_running", ""},
		{&conversation.SelectionChangeRefusal{Code: "checking_background_work", Message: "checking", State: "ready"}, 409, "checking_background_work", "1"},
		{&conversation.SelectionChangeRefusal{Code: "participant_not_found", Message: "missing"}, 404, "participant_not_found", ""},
		{conversation.ErrNotFound, 404, "not_found", ""},
		{conversation.ErrInvalidInput, 400, "invalid_request", ""},
		{conversation.ErrUnconfirmed, 503, "conversation_unconfirmed", "2"},
	} {
		fixture.selectionErr = test.err
		w = pairCall(t, mux, http.MethodPatch, path, body, nil)
		if w.Code != test.status || !strings.Contains(w.Body.String(), `"code":"`+test.code+`"`) || w.Header().Get("Retry-After") != test.delay {
			t.Fatalf("%s = %d %s, headers %v", test.code, w.Code, w.Body.String(), w.Header())
		}
		if test.code == "participant_turn_running" && !strings.Contains(w.Body.String(), `"reason":"working"`) {
			t.Fatalf("missing participant state: %s", w.Body.String())
		}
	}
	readOnly := conversationTestMux(t, fixture, "sessions:read")
	if w := pairCall(t, readOnly, http.MethodPatch, path, body, nil); w.Code != 401 {
		t.Fatalf("read-only token = %d %s", w.Code, w.Body.String())
	}
}
