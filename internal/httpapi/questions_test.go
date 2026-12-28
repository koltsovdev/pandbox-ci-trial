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
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

type questionFixture struct {
	answered conversation.AnswerRequest
	decided  conversation.MergeDecision
	err      error
}

func (f *questionFixture) DecideMergeRequest(_ context.Context, decision conversation.MergeDecision) error {
	f.decided = decision
	return f.err
}

func (f *questionFixture) MergeRequestPipeline(context.Context, string, string, int64) ([]gitlab.PipelineJob, bool, error) {
	return []gitlab.PipelineJob{
		{Name: "unit", Stage: "test", Status: "success", URL: "https://gitlab.example/jobs/3", Duration: 62 * time.Second, Runs: 2},
		{Name: "lint", Stage: "test", Status: "failed", URL: "https://gitlab.example/jobs/4", Optional: true, Runs: 1, CodeQuality: &gitlab.CodeQuality{
			Findings: []gitlab.Finding{{Severity: "major", Description: "Slow", Path: "a.go", Line: 7, URL: "https://gitlab.example/a.go#L7"}}, More: 3}},
		{Name: "scan", Stage: "test", Status: "failed", URL: "https://gitlab.example/jobs/5", Runs: 1, CodeQuality: &gitlab.CodeQuality{Unreadable: true}},
	}, true, f.err
}

func (f *questionFixture) Questions(context.Context, string) (conversation.QuestionList, error) {
	return conversation.QuestionList{Closed: []conversation.QuestionView{}, Open: []conversation.QuestionView{{
		ConversationID: "room", SessionID: "sandbox", Question: conversation.Question{Number: 17, State: conversation.QuestionOpen,
			QuestionForm: conversation.QuestionForm{Question: "Which one?", BlocksTask: true}}}}}, f.err
}

func (f *questionFixture) ReadQuestionImage(_ context.Context, owner, id string, number int64, index int) (string, []byte, error) {
	if owner != auth.OwnerID || id != "room" || number != 17 || index != 0 {
		return "", nil, conversation.ErrNotFound
	}
	return "image/png", []byte("saved image"), f.err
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
	const image = "/v1/conversations/room/questions/17/images/"
	want(call("GET", image+"0", "", token), http.StatusForbidden, "browser_owner_required")
	want(call("GET", image+"0", "", func(r *http.Request) { r.Header.Del("Cookie") }), http.StatusUnauthorized, "error")
	for _, index := range []string{"-1", "none", "1"} {
		want(call("GET", image+index, "", nil), http.StatusNotFound, "not_found")
	}
	result := call("GET", image+"0", "", nil)
	want(result, http.StatusOK, "saved image")
	if result.Header().Get("Cache-Control") != "no-store" || result.Header().Get("Content-Type") != "image/png" || result.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("image headers = %v", result.Header())
	}
	fixture.err = conversation.ErrUnavailable
	want(call("GET", image+"0", "", nil), http.StatusServiceUnavailable, "image_unavailable")
	fixture.err = nil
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

	const decision, pipeline = "/v1/conversations/room/merge-requests/18/decision", "/v1/conversations/room/merge-requests/18/pipeline"
	const merge = `{"action":"merge","sha":"head","text":"Thanks."}`
	fixture.err = nil
	want(call("POST", decision, merge, token), http.StatusBadRequest, "ambiguous_credentials")
	want(call("POST", decision, merge, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }), http.StatusForbidden, "origin_forbidden")
	want(call("POST", decision, merge, func(r *http.Request) { r.Header.Del("Idempotency-Key") }), http.StatusBadRequest, "idempotency_key_required")
	want(call("GET", pipeline, "", token), http.StatusForbidden, "browser_owner_required")
	if fixture.decided.Number != 0 {
		t.Fatalf("a refused decision reached the conversation: %+v", fixture.decided)
	}
	want(call("POST", decision, merge, nil), http.StatusNoContent, "")
	if fixture.decided != (conversation.MergeDecision{OwnerID: auth.OwnerID, ConversationID: "room", Number: 18,
		MergeChoice: conversation.MergeChoice{Action: "merge", SHA: "head", Text: "Thanks."}, IdempotencyKey: "key"}) {
		t.Fatalf("decision = %+v", fixture.decided)
	}
	want(call("GET", pipeline, "", nil), http.StatusOK, `{"jobs":[{"name":"unit","stage":"test","status":"success","url":"https://gitlab.example/jobs/3","optional":false,"seconds":62,"runs":2},`+
		`{"name":"lint","stage":"test","status":"failed","url":"https://gitlab.example/jobs/4","optional":true,"seconds":0,"runs":1,`+
		`"code_quality":{"unreadable":false,"findings":[{"severity":"major","description":"Slow","path":"a.go","line":7,"url":"https://gitlab.example/a.go#L7"}],"more":3}},`+
		`{"name":"scan","stage":"test","status":"failed","url":"https://gitlab.example/jobs/5","optional":false,"seconds":0,"runs":1,"code_quality":{"unreadable":true,"findings":[],"more":0}}],"more":true}`)
	for _, tc := range []struct {
		err    error
		status int
		text   string
	}{
		{conversation.ErrMergeRequestChanged, http.StatusConflict, `"merge_request_changed"`},
		{conversation.ErrMergeDeciding, http.StatusConflict, `"decision_in_progress"`},
		{conversation.ErrInvalidInput, http.StatusBadRequest, `Choose merge, merge_delete_branch, close or return.`},
		{&conversation.MergeRefusedError{Action: conversation.MergeClose}, http.StatusConflict, `GitLab did not close it"`},
		{&conversation.MergeRefusedError{Status: "not approved"}, http.StatusConflict, `GitLab did not merge it: not approved"`},
		{&conversation.MergeRefusedError{}, http.StatusConflict, `GitLab did not merge it"`},
		{conversation.ErrMergeForbidden, http.StatusForbidden, `"gitlab_forbidden"`},
		{conversation.ErrMergeLimited, http.StatusTooManyRequests, `"gitlab_limited"`},
		{conversation.ErrQuestionClosed, http.StatusConflict, `"question_closed"`},
		{conversation.ErrUnconfirmed, http.StatusServiceUnavailable, `"conversation_unconfirmed"`},
	} {
		fixture.err = tc.err
		want(call("POST", decision, merge, nil), tc.status, tc.text)
	}
	fixture.err = gitlab.ErrResourceNotFound
	want(call("GET", pipeline, "", nil), http.StatusNotFound, "not_found")
	fixture.err = gitlab.ErrRateLimited
	want(call("GET", pipeline, "", nil), http.StatusServiceUnavailable, "gitlab_unavailable")
}
