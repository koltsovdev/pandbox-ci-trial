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
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

func (f *questionFixture) ApplyQuestionAction(_ context.Context, in conversation.QuestionActionRequest) (conversation.QuestionAction, error) {
	f.request = in
	return f.action, f.err
}

type questionFixture struct {
	request  conversation.QuestionActionRequest
	action   conversation.QuestionAction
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
	const undo = "/v1/conversations/room/questions/17/undo"
	const byID = "/v1/conversations/room/question-actions/action/undo"
	for _, path := range []string{undo, byID} {
		want(call("POST", path, "", token), 400, "ambiguous_credentials")
		want(call("POST", path, "", func(r *http.Request) { r.Header.Del("Origin") }), 403, "origin_forbidden")
		want(call("POST", path, "{}", nil), 400, "invalid_request")
	}
	fixture.action = conversation.QuestionAction{Kind: "answer", ID: "action", ConversationID: "room", Number: 17, State: conversation.AnswerPending, Deadline: now.Add(time.Minute)}
	want(call("POST", answer, `{"undo":true,"choice":1}`, nil), 202, `"can_undo":true`)
	if fixture.request.Access.Version != 1 || fixture.request.Access.Generation != 1 || fixture.request.Access.DeviceID != "" {
		t.Fatal(fixture.request)
	}
	fixture.err = conversation.ErrSandboxClosing
	want(call("POST", answer, `{"undo":true,"choice":1}`, nil), http.StatusConflict, "sandbox_closing")
	fixture.err = conversation.ErrBacklog
	backlog := call("POST", answer, `{"undo":true,"choice":1}`, nil)
	want(backlog, http.StatusServiceUnavailable, "conversation_backlog")
	if backlog.Header().Get("Retry-After") != "5" {
		t.Fatal("missing retry delay")
	}
	fixture.err = nil
	fixture.action.State = conversation.AnswerCancelled
	want(call("POST", byID, "", func(r *http.Request) { r.Header.Del("Idempotency-Key") }), 200, `"state":"cancelled"`)
	if fixture.request.ActionID != "action" || !fixture.request.Cancel || fixture.request.IdempotencyKey != "" {
		t.Fatal(fixture.request)
	}
	want(call("POST", undo, "", nil), 200, `"server_time"`)
	if fixture.request.IdempotencyKey != "key" || !fixture.request.Cancel || fixture.request.Number != 17 {
		t.Fatal(fixture.request)
	}

	want(call("GET", image+"0", "", token), http.StatusForbidden, "browser_owner_required")
	want(call("GET", image+"0", "", func(r *http.Request) { r.Header.Del("Cookie") }), http.StatusUnauthorized, "error")
	for _, index := range []string{"-1", "none", "1", "1?preview=card", "1?preview=thumb"} {
		want(call("GET", image+index, "", nil), http.StatusNotFound, "not_found")
	}
	result := call("GET", image+"0", "", nil)
	want(result, http.StatusOK, "saved image")
	if result.Header().Get("Cache-Control") != "no-store" || result.Header().Get("Content-Type") != "image/png" || result.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("image headers = %v", result.Header())
	}
	fixture.err = conversation.ErrUnavailable
	for _, suffix := range []string{"", "?preview=card", "?preview=thumb"} {
		want(call("GET", image+"0"+suffix, "", nil), http.StatusServiceUnavailable, "image_unavailable")
	}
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
		{conversation.ErrSandboxClosing, http.StatusConflict, "sandbox_closing"},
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
		{&conversation.MergeRefusedError{}, http.StatusConflict, `GitLab did not merge it"`},
		{conversation.ErrMergeForbidden, http.StatusForbidden, `"gitlab_forbidden"`},
		{conversation.ErrMergeLimited, http.StatusTooManyRequests, `"gitlab_limited"`},
		{conversation.ErrQuestionClosed, http.StatusConflict, `"question_closed"`},
		{conversation.ErrUnconfirmed, http.StatusServiceUnavailable, `"conversation_unconfirmed"`},
	} {
		fixture.err = tc.err
		want(call("POST", decision, merge, nil), tc.status, tc.text)
	}
	for _, tc := range []struct {
		host, status, message string
	}{
		{"github", "dirty", "GitHub did not merge it: it has conflicts with the target branch."},
		{"github", "blocked", "GitHub did not merge it: the rules of the repository block it, for example a missing review or check."},
		{"github", "clean", "GitHub refused the decision. Check the pull request before trying again."},
		{"", "not_approved", "GitLab did not merge it: not approved"},
	} {
		request := conversation.MergeRequest{Host: tc.host}
		fixture.err = request.Refusal(conversation.MergeKeepBranch, tc.status)
		want(call("POST", decision, merge, nil), http.StatusConflict, `"code":"merge_refused","message":"`+tc.message+`"`)
	}
	fixture.err = gitlab.ErrResourceNotFound
	want(call("GET", pipeline, "", nil), http.StatusNotFound, "not_found")
	fixture.err = gitlab.ErrRateLimited
	want(call("GET", pipeline, "", nil), http.StatusServiceUnavailable, "gitlab_unavailable")
}

// A reconnect can outlive the runner. Exercise the HTTP handler and the
// real command lookup against the same already answered question.
type answeredQuestionStore struct{ conversation.Repository }

func (answeredQuestionStore) ConversationByID(_ context.Context, id string) (conversation.Conversation, error) {
	a := &conversation.QuestionAction{ID: "original", Kind: "answer", ConversationID: id, Number: 17, Choice: 1, State: conversation.AnswerExecuted}
	return conversation.Conversation{ID: id, OwnerID: auth.OwnerID, Status: conversation.StatusStopped,
		Questions: []conversation.Question{{Number: 17, State: conversation.QuestionAnswered, Answer: "Send", Action: a}}}, nil
}

func (answeredQuestionStore) CommandByKey(_ context.Context, id, key string) (conversation.Command, error) {
	if key != "accepted" {
		return conversation.Command{}, conversation.ErrNotFound
	}
	// Persisted fingerprint of choice 1 and text "Send" for question 17.
	return conversation.Command{Operation: &conversation.OperationCommand{
		ConversationID: id, QuestionNumber: 17, OperationID: "original", Kind: "question_answer", IdempotencyKey: key,
		Fingerprint: "c4d3161a6785169708c11f1ce0dfcbaa9f007e1da80bd2af31f551ff017ba927",
	}}, nil
}

func TestQuestionActionReplayAfterClosure(t *testing.T) {
	engine := conversation.NewService(answeredQuestionStore{}, nil, nil, nil)
	defer engine.Close()
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = engine })
	post := func(key string) *httptest.ResponseRecorder {
		r := withBrowser(httptest.NewRequest(http.MethodPost, mobileAnswerPath, strings.NewReader(`{"choice":1,"text":"Send","undo":true}`)), f.browser, true)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		return f.serve(r)
	}
	wantError(t, post("unknown"), http.StatusConflict, "question_closed")
	got := post("accepted")
	type actionResponse struct {
		Action conversation.QuestionAction `json:"action"`
	}
	var result, conflict actionResponse
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &result) != nil || result.Action.ID != "original" ||
		result.Action.State != conversation.AnswerExecuted || result.Action.Text != "Send" || result.Action.CanUndo {
		t.Fatal(got.Code, got.Body)
	}
	undo := httptest.NewRequest(http.MethodPost, "/v1/conversations/room/questions/17/undo", nil)
	undo.Header.Set("Idempotency-Key", "accepted")
	late := f.serve(withBrowser(undo, f.browser, true))
	wantError(t, late, http.StatusConflict, "undo_expired")
	if json.Unmarshal(late.Body.Bytes(), &conflict) != nil || conflict.Action != result.Action {
		t.Fatal("late Undo did not return the complete executed answer", late.Body)
	}
}

func TestQuestionTextLimits(t *testing.T) {
	engine := conversation.NewService(answeredQuestionStore{}, nil, nil, nil)
	defer engine.Close()
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = engine })
	// Even when JSON escapes each surrogate, the conversation service
	// decides whether the text is too long. This store has only closed cards.
	text := strings.Repeat(`\ud83c\udf0d`, 20_000)
	for _, path := range []string{mobileAnswerPath, mobileDecisionPath} {
		for _, undo := range []string{"false", "true"} {
			post := func(text string) *httptest.ResponseRecorder {
				fields := ""
				if path == mobileDecisionPath {
					fields = `"action":"return","sha":"head",`
				}
				body := `{` + fields + `"undo":` + undo + `,"text":" ` + text + ` "}`
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "unknown")
				return f.serve(withBrowser(req, f.browser, true))
			}
			wantError(t, post(text), http.StatusConflict, "question_closed")
			wantError(t, post(text+"🌍"), http.StatusRequestEntityTooLarge, "answer_too_long")
			wantError(t, post(strings.Repeat("a", 256<<10)), http.StatusRequestEntityTooLarge, "answer_too_long")
		}
	}
}
