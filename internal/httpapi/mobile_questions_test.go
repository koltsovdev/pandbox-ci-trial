package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type mobileQuestionService struct {
	ConversationService
	questionFixture
	owner string
}

func (s *mobileQuestionService) Questions(ctx context.Context, owner string) (conversation.QuestionList, error) {
	s.owner = owner
	list, err := s.questionFixture.Questions(ctx, owner)
	list.Open[0].MessageID = mobileSecret
	list.Open[0].Images = []conversation.QuestionImage{{Caption: "Preview", Type: "image/png", Width: 640, Height: 480, Size: 11, SHA256: mobileSecret}}
	return list, err
}

func TestMobileQuestionsArePrivate(t *testing.T) {
	service := &mobileQuestionService{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = service })
	request := func(token string) *httptest.ResponseRecorder {
		return f.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/questions", nil), token))
	}
	device := request(f.signIn())
	body := device.Body.String()
	if device.Code != 200 || service.owner != auth.OwnerID || device.Header().Get("Cache-Control") != "no-store" || strings.Contains(body, mobileSecret) || !strings.Contains(body, `"number":17`) || !strings.Contains(body, `"merges":[]`) {
		t.Fatal(device.Code, body)
	}
	if !strings.Contains(body, `"images":[{"caption":"Preview","type":"image/png","width":640,"height":480,"size":11}]`) {
		t.Fatal(body)
	}
	browser := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, "/v1/questions", nil), f.browser, true))
	if browser.Code != 200 || !strings.Contains(browser.Body.String(), mobileSecret) {
		t.Fatal(browser.Code, browser.Body)
	}
	service.owner = ""
	_, token, err := f.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read", "sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, request(token), 403, "browser_owner_required")
	if service.owner != "" {
		t.Fatal("service token reached questions")
	}
}

func TestMobileQuestionImage(t *testing.T) {
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = &mobileQuestionService{} })
	request := func(token, index string) *httptest.ResponseRecorder {
		const path = "/v1/conversations/room/questions/17/images/"
		return f.serve(withBearer(httptest.NewRequest(http.MethodGet, path+index, nil), token))
	}
	token := f.signIn()
	image := request(token, "0")
	if image.Code != http.StatusOK || image.Body.String() != "saved image" {
		t.Fatal(image.Code, image.Body)
	}
	if h := image.Header(); h.Get("Content-Type") != "image/png" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(image.Header())
	}
	wantError(t, request(token, "1"), http.StatusNotFound, "not_found")
	_, automation, err := f.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read", "sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, request(automation, "0"), http.StatusForbidden, "browser_owner_required")
	if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "?preview=card", "?preview=thumb"} {
		wantMobile401(t, request(token, "0"+suffix), "revoked")
	}

	// Sign in as another owner. The saved image still belongs to auth.OwnerID.
	f.store.mu.Lock()
	f.store.owner.ID = "other"
	f.store.mu.Unlock()
	other := f.signIn()
	for _, suffix := range []string{"", "?preview=card", "?preview=thumb"} {
		wantError(t, request(other, "0"+suffix), http.StatusNotFound, "not_found")
	}
}

const (
	mobileAnswerPath   = "/v1/conversations/room/questions/17/answer"
	mobileDecisionPath = "/v1/conversations/room/merge-requests/18/decision"
	mobilePipelinePath = "/v1/conversations/room/merge-requests/18/pipeline"
)

func (s *mobileQuestionService) AnswerQuestion(ctx context.Context, req conversation.AnswerRequest) (conversation.Message, error) {
	s.answered = req
	return conversation.Message{ID: "message-1", To: conversation.Primary, State: conversation.MessageAccepted, Delivery: conversation.DeliverySteer, Revision: 1, Text: "Use CSV.", AcceptedAt: commandsTime(2)}, s.err
}

func mobileQuestionRequest(token, path, body string) *http.Request {
	method := http.MethodPost
	if path == mobilePipelinePath {
		method = http.MethodGet
	}
	req := withBearer(httptest.NewRequest(method, path, strings.NewReader(body)), token)
	if method == http.MethodPost {
		req.Header.Set("Idempotency-Key", "choice-1")
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func TestMobileQuestionActions(t *testing.T) {
	service := &mobileQuestionService{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = service })
	token := f.signIn()
	_, automation, err := f.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read", "sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	const answer = `{"choice":1,"text":"Use CSV."}`
	const decision = `{"action":"merge","sha":"head"}`
	for _, path := range []string{mobileAnswerPath, mobileDecisionPath, mobilePipelinePath} {
		body := decision
		if path == mobileAnswerPath {
			body = answer
		}
		response := f.serve(mobileQuestionRequest(automation, path, body))
		if path == mobilePipelinePath {
			wantError(t, response, 403, "browser_owner_required")
		} else {
			wantError(t, response, 400, "ambiguous_credentials")
		}
		if path != mobilePipelinePath {
			req := mobileQuestionRequest(token, path, body)
			req.Header.Del("Idempotency-Key")
			wantError(t, f.serve(req), 400, "idempotency_key_required")
		}
	}
	if service.answered.Number != 0 || service.decided.Number != 0 {
		t.Fatal("refusal reached service")
	}
	// Both retries must reach the conversation service unchanged. Its
	// replay and commit checks are covered by the conversation tests.
	for range 2 {
		response := f.serve(mobileQuestionRequest(token, mobileAnswerPath, answer))
		if response.Code != 202 || service.answered != (conversation.AnswerRequest{OwnerID: auth.OwnerID, ConversationID: "room", Number: 17, Choice: 1, Text: "Use CSV.", IdempotencyKey: "choice-1"}) {
			t.Fatal(response.Code, response.Body, service.answered)
		}
		goldenMobileResponse(t, "question_answer_accepted.json", response)
		response = f.serve(mobileQuestionRequest(token, mobileDecisionPath, decision))
		if response.Code != 204 || response.Body.Len() != 0 || service.decided != (conversation.MergeDecision{OwnerID: auth.OwnerID, ConversationID: "room", Number: 18, MergeChoice: conversation.MergeChoice{Action: "merge", SHA: "head"}, IdempotencyKey: "choice-1"}) {
			t.Fatal(response.Code, response.Body, service.decided)
		}
		goldenMobileResponse(t, "merge_decision_no_content.json", response)
	}
	for i, input := range []string{
		`{"action":"merge_delete_branch","sha":"head"}`,
		`{"action":"close","sha":"head"}`,
		`{"action":"return","text":"Add tests."}`,
	} {
		req := mobileQuestionRequest(token, mobileDecisionPath, input)
		req.Header.Set("Idempotency-Key", fmt.Sprintf("action-%d", i))
		result := f.serve(req)
		if result.Code != 204 || result.Body.Len() != 0 {
			t.Fatal(input, result.Code, result.Body)
		}
	}
	response := f.serve(mobileQuestionRequest(token, mobilePipelinePath, ""))
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body)
	}
	goldenMobileResponse(t, "merge_pipeline.json", response)
	for _, tc := range []struct {
		err    error
		code   string
		status int
	}{
		{conversation.ErrQuestionClosed, "question_closed", 409},
		{conversation.ErrMergeRequestChanged, "merge_request_changed", 409},
		{conversation.ErrMergeDeciding, "decision_in_progress", 409},
		{&conversation.MergeRefusedError{Action: conversation.MergeKeepBranch, Status: "not approved"}, "merge_refused", 409},
		{conversation.ErrMergeForbidden, "gitlab_forbidden", 403},
		{conversation.ErrMergeLimited, "gitlab_limited", 429},
		{conversation.ErrUnconfirmed, "conversation_unconfirmed", 503},
	} {
		service.err = tc.err
		path, body := mobileDecisionPath, decision
		if tc.err == conversation.ErrQuestionClosed {
			path, body = mobileAnswerPath, answer
		}
		response := f.serve(mobileQuestionRequest(token, path, body))
		wantError(t, response, tc.status, tc.code)
		goldenMobileResponse(t, "error_"+tc.code+".json", response)
		if tc.err == conversation.ErrUnconfirmed && response.Header().Get("Retry-After") != "2" {
			t.Fatal("missing retry delay")
		}
	}
}

// Run after the initial gate, while the handler is consuming the body.
type changedDeviceBody struct {
	io.ReadCloser
	change func()
}

func (b *changedDeviceBody) Read(p []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.ReadCloser.Read(p)
}

func TestMobileDecisionRechecksDevice(t *testing.T) {
	service := &mobileQuestionService{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = service })
	for _, reason := range []string{"revoked", "expired", "invalid", "unavailable"} {
		t.Run(reason, func(t *testing.T) {
			token := f.signIn()
			req := mobileQuestionRequest(token, mobileDecisionPath, `{"action":"close","sha":"head"}`)
			change := func() {
				f.store.mu.Lock()
				defer f.store.mu.Unlock()
				d := f.store.devices[deviceID(token)]
				now := time.Now()
				switch reason {
				case "revoked":
					d.RevokedAt = &now
				case "expired":
					d.ExpiresAt = now.Add(-time.Minute)
				case "invalid":
					d.OwnerID = "other"
				case "unavailable":
					f.store.deviceReadErr = errors.New("offline")
				}
				f.store.devices[d.ID] = d
			}
			if reason == "invalid" {
				change()
			} else {
				req.Body = &changedDeviceBody{req.Body, change}
			}
			result := f.serve(req)
			if reason == "unavailable" {
				wantError(t, result, 503, "dependency_unavailable")
			} else {
				wantMobile401(t, result, reason)
			}
			if service.decided.Number != 0 {
				t.Fatal("refused decision reached service")
			}
		})
	}
}

func TestMobileQuestionUndo(t *testing.T) {
	s := &mobileQuestionService{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = s })
	token := f.signIn()
	const undo = "/v1/conversations/room/questions/17/undo"
	const byID = "/v1/conversations/room/question-actions/action/undo"
	const body = `{"choice":1,"text":"Send","undo":true}`
	s.action = conversation.QuestionAction{Kind: "answer", Number: 17, ID: "action", ConversationID: "room", State: conversation.AnswerPending, Text: "Send", Choice: 1, Deadline: time.Now().Add(time.Minute), Access: auth.DeferredAccess{DeviceID: mobileSecret}}
	check := func(r *http.Request, status int, code string, canUndo bool) {
		t.Helper()
		response := f.serve(r)
		if code != "" {
			wantError(t, response, status, code)
		}
		var got struct {
			ServerTime string                      `json:"server_time"`
			Action     conversation.QuestionAction `json:"action"`
		}
		if response.Code != status || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), mobileSecret) || json.Unmarshal(response.Body.Bytes(), &got) != nil || got.Action.ID != "action" || got.Action.CanUndo != canUndo || got.Action.Text != "Send" || got.Action.UndoUntil != conversation.QuestionTime(s.action.Deadline) {
			t.Fatal(response.Code, response.Body)
		}
		if _, err := time.Parse("2006-01-02T15:04:05.000Z", got.ServerTime); err != nil {
			t.Fatal(err)
		}
	}
	check(mobileQuestionRequest(token, mobileAnswerPath, body), 202, "", true)
	if s.request.OwnerID != auth.OwnerID || s.request.Access.DeviceID != deviceID(token) || s.request.Access.Epoch == "" || s.request.Text != "Send" || s.request.Cancel {
		t.Fatal(s.request)
	}
	s.err = &conversation.AnswerConflict{Action: s.action}
	check(mobileQuestionRequest(token, mobileAnswerPath, `{"choice":2}`), 409, "decision_in_progress", true)
	s.action.State = conversation.AnswerExecuted
	s.err = &conversation.AnswerConflict{Action: s.action, Expired: true}
	check(mobileQuestionRequest(token, byID, ""), 409, "undo_expired", false)
	s.err = nil
	s.action.State = conversation.AnswerCancelled
	check(mobileQuestionRequest(token, mobileAnswerPath, body), 200, "", false)
	req := mobileQuestionRequest(token, byID, "")
	req.Header.Del("Idempotency-Key")
	check(req, 200, "", false)
	if !s.request.Cancel || s.request.ActionID != "action" || s.request.IdempotencyKey != "" {
		t.Fatal(s.request)
	}
	check(mobileQuestionRequest(token, undo, ""), 200, "", false)
	if !s.request.Cancel || s.request.IdempotencyKey != "choice-1" || s.request.Number != 17 {
		t.Fatal(s.request)
	}
	req = mobileQuestionRequest(token, undo, "")
	req.Header.Del("Idempotency-Key")
	wantError(t, f.serve(req), 400, "idempotency_key_required")
	s.err = conversation.ErrIdempotencyConflict
	wantError(t, f.serve(mobileQuestionRequest(token, undo, "")), 409, "idempotency_conflict")
	s.err = nil
	s.request = conversation.QuestionActionRequest{}
	req = mobileQuestionRequest(token, mobileAnswerPath, body)
	req.Body = &changedDeviceBody{req.Body, func() {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		d := f.store.devices[deviceID(token)]
		now := time.Now()
		d.RevokedAt = &now
		f.store.devices[d.ID] = d
	}}
	wantMobile401(t, f.serve(req), "revoked")
	wantMobile401(t, f.serve(mobileQuestionRequest(token, undo, "")), "revoked")
	if s.request.OwnerID != "" {
		t.Fatal("revoked device reached the runner")
	}
}

type delayedDecisionService struct {
	mobileQuestionService
	pending conversation.QuestionAction
}

func (s *delayedDecisionService) Questions(context.Context, string) (conversation.QuestionList, error) {
	now := time.Now()
	return conversation.QuestionList{ServerTime: conversation.QuestionTime(now), Open: []conversation.QuestionView{}, Closed: []conversation.QuestionView{}, Merges: []conversation.QuestionView{},
		Pending: []conversation.QuestionView{{Question: conversation.Question{Number: 18, State: conversation.QuestionOpen}, ConversationID: "room", SessionID: "sandbox",
			Merge: &conversation.MergeRequest{IID: 71, SHA: "head", TargetBranch: "main"}, Action: s.pending.View(now)}}}, nil
}

func TestMobileMergeActionCompatibility(t *testing.T) {
	s := &delayedDecisionService{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = s })
	token := f.signIn()
	a := conversation.QuestionAction{Kind: "merge_decision", Decision: "merge", ID: "decision", Number: 18, ConversationID: "room", State: conversation.AnswerPending,
		SHA: "head", TargetBranch: "main", Text: "Ship", Deadline: time.Now().Add(time.Minute), Access: auth.DeferredAccess{DeviceID: mobileSecret}}
	s.action = a
	const body = `{"action":"merge","undo":true,"target_branch":"main","sha":"head","text":"Ship"}`
	result := f.serve(mobileQuestionRequest(token, mobileDecisionPath, body))
	if result.Code != 202 || s.request.Merge == nil || s.request.Merge.Action != "merge" || s.request.TargetBranch != "main" || s.request.Access.DeviceID != deviceID(token) || !strings.Contains(result.Body.String(), `"can_undo":true`) {
		t.Fatal(result.Code, result.Body, s.request)
	}
	s.action.State = conversation.AnswerCancelled
	result = f.serve(mobileQuestionRequest(token, "/v1/conversations/room/merge-requests/18/undo", ""))
	if result.Code != 200 || !s.request.Cancel || s.request.Merge == nil || s.request.IdempotencyKey != "choice-1" {
		t.Fatal(result.Code, result.Body, s.request)
	}
	for _, state := range []string{conversation.AnswerPending, conversation.DecisionExecuting, conversation.DecisionChecking} {
		a.State = state
		s.pending = a
		s.err = &conversation.AnswerConflict{Action: a}
		for _, device := range []bool{true, false} {
			send := func(method, url, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, url, strings.NewReader(body))
				if method == "POST" {
					r.Header.Set("Idempotency-Key", "legacy")
					r.Header.Set("Content-Type", "application/json")
				}
				if device {
					return f.serve(withBearer(r, token))
				}
				return f.serve(withBrowser(r, f.browser, true))
			}
			list := send("GET", "/v1/questions", "")
			if list.Code != 200 || !strings.Contains(list.Body.String(), `"pending":[{`) || !strings.Contains(list.Body.String(), `"merges":[]`) {
				t.Fatal(list.Code, list.Body)
			}
			old := send("POST", mobileDecisionPath, `{"action":"merge","sha":"head"}`)
			wantError(t, old, 409, "decision_in_progress")
			for _, r := range []*httptest.ResponseRecorder{list, old} {
				for _, field := range []string{`"kind":"merge_decision"`, `"state":"` + state + `"`, `"action":"merge"`, `"target_branch":"main"`, `"sha":"head"`, fmt.Sprintf(`"can_undo":%t`, state == conversation.AnswerPending)} {
					if !strings.Contains(r.Body.String(), field) || strings.Contains(r.Body.String(), mobileSecret) {
						t.Fatal(field, r.Body)
					}
				}
			}
		}
	}
}
