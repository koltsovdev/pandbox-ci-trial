package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type questionFixture struct {
	answered conversation.AnswerRequest
	err      error
}

func (f *questionFixture) Questions(context.Context, string) (conversation.QuestionList, error) {
	return conversation.QuestionList{Closed: []conversation.QuestionView{}, Open: []conversation.QuestionView{{
		ConversationID: "room", SessionID: "sandbox", Question: conversation.Question{Number: 17, State: conversation.QuestionOpen,
			QuestionForm: conversation.QuestionForm{Question: "Which one?", BlocksTask: true}}}}}, f.err
}

func (f *questionFixture) AnswerQuestion(_ context.Context, request conversation.AnswerRequest) (conversation.Message, error) {
	f.answered = request
	return conversation.Message{ID: "message", State: conversation.MessageAccepted}, f.err
}

func TestQuestionsAreForTheOwnersBrowser(t *testing.T) {
	const site = "https://pandbox.example"
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	service, err := auth.NewService(&tokenActionStore{
		owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1,
			FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &questionFixture{}
	mux := http.NewServeMux()
	questionAPI{service: fixture, auth: authAPI{service: service, publicOrigin: site}}.register(mux)
	call := func(method, path, body string, change func(*http.Request)) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", site)
		request.Header.Set("Idempotency-Key", "key")
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		if change != nil {
			change(request)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		return response
	}
	want := func(response *httptest.ResponseRecorder, status int, text string) {
		t.Helper()
		if response.Code != status || !strings.Contains(response.Body.String(), text) {
			t.Fatalf("answer = %d %s, want %d with %q", response.Code, response.Body, status, text)
		}
	}
	const answer = "/v1/conversations/room/questions/17/answer"
	token := func(r *http.Request) { r.Header.Del("Cookie"); r.Header.Set("Authorization", "Bearer execution-token") }
	want(call("GET", "/v1/questions", "", nil), http.StatusOK, `"number":17,"question":"Which one?"`)
	want(call("GET", "/v1/questions", "", token), http.StatusForbidden, "browser_owner_required")
	want(call("POST", answer, `{"choice":1}`, token), http.StatusBadRequest, "ambiguous_credentials")
	want(call("POST", answer, `{"choice":1}`, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }), http.StatusForbidden, "origin_forbidden")
	want(call("POST", answer, `{"choice":1}`, func(r *http.Request) { r.Header.Del("Idempotency-Key") }), http.StatusBadRequest, "idempotency_key_required")
	want(call("POST", "/v1/conversations/room/questions/none/answer", `{"choice":1}`, nil), http.StatusNotFound, "not_found")
	if fixture.answered.Number != 0 {
		t.Fatalf("a refused request reached the conversation: %+v", fixture.answered)
	}
	want(call("POST", answer, `{"choice":2,"text":"Softly."}`, nil), http.StatusAccepted, `"id":"message"`)
	if fixture.answered != (conversation.AnswerRequest{OwnerID: auth.OwnerID, ConversationID: "room", Number: 17, Choice: 2, Text: "Softly.", IdempotencyKey: "key"}) {
		t.Fatalf("request = %+v", fixture.answered)
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{conversation.ErrQuestionClosed, http.StatusConflict, "question_closed"},
		{conversation.ErrQuestionNotFound, http.StatusNotFound, "not_found"},
		{conversation.ErrAnswerTooLong, http.StatusRequestEntityTooLarge, "answer_too_long"},
		{conversation.ErrInvalidInput, http.StatusBadRequest, "invalid_request"},
		{conversation.ErrUnavailable, http.StatusConflict, "conversation_not_active"},
		{conversation.ErrInboxFull, http.StatusTooManyRequests, "inbox_full"},
		{conversation.ErrUnconfirmed, http.StatusServiceUnavailable, "conversation_unconfirmed"},
	} {
		fixture.err = tc.err
		want(call("POST", answer, `{"choice":1}`, nil), tc.status, `"`+tc.code+`"`)
	}
	want(call("GET", "/v1/questions", "", nil), http.StatusServiceUnavailable, "questions_unavailable")
}
