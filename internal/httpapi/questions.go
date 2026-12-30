package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

// QuestionService reads and answers the questions agents put to the user.
type QuestionService interface {
	Questions(ctx context.Context, ownerID string) (conversation.QuestionList, error)
	ReadQuestionImage(ctx context.Context, ownerID, conversationID string, number int64, index int) (string, []byte, error)
	ApplyQuestionAction(context.Context, conversation.QuestionActionRequest) (conversation.QuestionAction, error)
	AnswerQuestion(context.Context, conversation.AnswerRequest) (conversation.Message, error)
	DecideMergeRequest(context.Context, conversation.MergeDecision) error
	MergeRequestPipeline(ctx context.Context, ownerID, conversationID string, number int64) (jobs []mergerequest.PipelineJob, more bool, err error)
}

// questionAPI serves the owner. Service credentials cannot read or answer questions.
type questionAPI struct {
	service     QuestionService
	previewSlot chan struct{}
	auth        authAPI
}

func (api questionAPI) register(mux routes) {
	api.previewSlot = make(chan struct{}, 1)
	mux.HandleFunc("GET /v1/questions", api.auth.authorizeOwnerBrowserOrMobile("Questions", api.list))
	mux.HandleFunc("GET /v1/conversations/{id}/questions/{number}/images/{index}", api.auth.authorizeOwnerBrowserOrMobile("Questions", api.image))
	mux.HandleFunc("POST /v1/conversations/{id}/questions/{number}/answer", api.auth.questionMutation(api.answer))
	mux.HandleFunc("POST /v1/conversations/{id}/questions/{number}/undo", api.auth.questionMutation(api.undo))
	mux.HandleFunc("POST /v1/conversations/{id}/question-actions/{action_id}/undo", api.auth.questionMutation(api.undo))
	mux.HandleFunc("POST /v1/conversations/{id}/merge-requests/{number}/decision", api.auth.questionMutation(api.decide))
	mux.HandleFunc("POST /v1/conversations/{id}/merge-requests/{number}/undo", api.auth.questionMutation(api.undoMerge))
	mux.HandleFunc("GET /v1/conversations/{id}/merge-requests/{number}/pipeline", api.auth.authorizeOwnerBrowserOrMobile("Questions", api.pipeline))
}

func (api questionAPI) list(w http.ResponseWriter, r *http.Request, owner string) {
	w.Header().Set("Cache-Control", "no-store")
	list, err := api.service.Questions(r.Context(), owner)
	if err != nil {
		logRequestError(r, "list questions", err)
		writeAPIError(w, http.StatusServiceUnavailable, "questions_unavailable", "Questions are unavailable")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		writeJSON(w, http.StatusOK, mobileview.FromQuestions(list))
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (api questionAPI) image(w http.ResponseWriter, r *http.Request, owner string) {
	w.Header().Set("Cache-Control", "no-store")
	number, known := questionNumber(w, r)
	if !known {
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		writeAPIError(w, http.StatusNotFound, "not_found", "Image not found")
		return
	}
	kind, data, err := api.readQuestionImage(r, owner, number, index)
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Image not found")
	case err != nil:
		if r.Context().Err() == nil {
			logRequestError(r, "read question image", err)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "image_unavailable", "Image could not be read")
	default:
		w.Header().Set("Content-Type", kind)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
	}
}

// A supplementary character may occupy twelve bytes as a JSON surrogate pair.
const answerJSONLimit = 256 << 10

func decodeAnswerJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	return decodeJSONWithin(w, r, destination, answerJSONLimit, func() {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "answer_too_long", "The answer is too long")
	})
}

// Only clients explicitly opting in defer the message on the server.
func (api questionAPI) answer(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		Undo   bool   `json:"undo"`
		Choice int    `json:"choice"`
		Text   string `json:"text"`
	}
	if !decodeAnswerJSON(w, r, &input) {
		return
	}
	key, keyed := questionKey(w, r)
	if !keyed {
		return
	}
	number, known := questionNumber(w, r)
	if !known {
		return
	}
	in := conversation.AnswerRequest{OwnerID: principal.Owner.ID, ConversationID: r.PathValue("id"),
		Number: number, Choice: input.Choice, Text: input.Text, IdempotencyKey: key}
	if input.Undo {
		api.applyAction(w, r, principal, conversation.QuestionActionRequest{AnswerRequest: in, Access: principal.DeferredAccess()})
		return
	}
	message, err := api.service.AnswerQuestion(r.Context(), in)
	if err == nil {
		writeJSON(w, http.StatusAccepted, map[string]any{"message": messageForCaller(r, message)})
		return
	}
	writeQuestionError(w, r, "answer question", message, err)
}

func (api questionAPI) undo(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	api.undoAction(w, r, principal, nil)
}
func (api questionAPI) undoMerge(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	api.undoAction(w, r, principal, &conversation.MergeChoice{})
}
func (api questionAPI) undoAction(w http.ResponseWriter, r *http.Request, principal auth.Principal, merge *conversation.MergeChoice) {
	var first [1]byte
	if _, err := io.ReadFull(r.Body, first[:]); err != io.EOF {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Undo takes no request body")
		return
	}
	in := conversation.QuestionActionRequest{Merge: merge, Cancel: true, ActionID: r.PathValue("action_id")}
	in.OwnerID, in.ConversationID = principal.Owner.ID, r.PathValue("id")
	if in.ActionID == "" {
		var ok bool
		if in.IdempotencyKey, ok = questionKey(w, r); !ok {
			return
		}
		if in.Number, ok = questionNumber(w, r); !ok {
			return
		}
	}
	api.applyAction(w, r, principal, in)
}

func (api questionAPI) applyAction(w http.ResponseWriter, r *http.Request, principal auth.Principal, in conversation.QuestionActionRequest) {
	if principal.Device != nil {
		if refusal := api.auth.recheckDevice(r, principal); refusal != nil {
			refusal.write(w)
			return
		}
	}
	a, err := api.service.ApplyQuestionAction(r.Context(), in)
	if err != nil {
		if in.Merge != nil && errors.Is(err, conversation.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "A deferred decision requires sha, a merge needs target_branch and a return needs text")
		} else if in.Merge != nil {
			writeMergeError(w, r, err)
		} else {
			writeQuestionError(w, r, "apply question action", conversation.Message{}, err)
		}
		return
	}
	status := http.StatusOK
	if a.Active() {
		status = http.StatusAccepted
	}
	writeAction(w, r, status, a, "", "")
}

func writeAction(w http.ResponseWriter, r *http.Request, status int, a conversation.QuestionAction, code, message string) {
	now := time.Now()
	view := a.View(now)
	result := map[string]any{"server_time": conversation.QuestionTime(now), "action": view}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		result["action"] = mobileview.FromQuestionAction(view)
	}
	if code != "" {
		result["error"] = map[string]string{"code": code, "message": message}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, result)
}

func questionKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return "", false
	}
	return key, true
}

func questionNumber(w http.ResponseWriter, r *http.Request) (int64, bool) {
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number <= 0 {
		writeAPIError(w, http.StatusNotFound, "not_found", "Question not found")
		return 0, false
	}
	return number, true
}

func writeQuestionError(w http.ResponseWriter, r *http.Request, operation string, message conversation.Message, err error) {
	var conflict *conversation.AnswerConflict
	switch {
	case errors.As(err, &conflict):
		code, text := "decision_in_progress", "Another action on this card is in progress"
		if conflict.Expired {
			code, text = "undo_expired", "This action can no longer be cancelled"
		}
		writeAction(w, r, http.StatusConflict, conflict.Action, code, text)
	case errors.Is(err, conversation.ErrQuestionNotFound), errors.Is(err, conversation.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Question not found")
	case errors.Is(err, conversation.ErrQuestionClosed):
		writeAPIError(w, http.StatusConflict, "question_closed", "This question is already closed")
	case errors.Is(err, conversation.ErrAnswerTooLong):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "answer_too_long", "The answer is too long")
	case errors.Is(err, conversation.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Choose one of the options or write an answer")
	case errors.Is(err, conversation.ErrUnconfirmed):
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusServiceUnavailable, "conversation_unconfirmed", "The outcome is not known yet; repeat the request with the same Idempotency-Key")
	default:
		writeMessageError(w, r, operation, message, err)
	}
}

// decide merges, closes or returns the merge request of an open card. The
// answer comes once the host has shown the result.
func (api questionAPI) decide(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		Undo         bool   `json:"undo"`
		TargetBranch string `json:"target_branch"`
		Action       string `json:"action"`
		SHA          string `json:"sha"`
		Text         string `json:"text"`
	}
	if !decodeAnswerJSON(w, r, &input) {
		return
	}
	key, keyed := questionKey(w, r)
	if !keyed {
		return
	}
	number, known := questionNumber(w, r)
	if !known {
		return
	}
	choice := conversation.MergeChoice{Action: input.Action, SHA: input.SHA, Text: input.Text}
	if input.Undo {
		in := conversation.QuestionActionRequest{AnswerRequest: conversation.AnswerRequest{OwnerID: principal.Owner.ID, ConversationID: r.PathValue("id"), Number: number, IdempotencyKey: key}, Merge: &choice, TargetBranch: input.TargetBranch, Access: principal.DeferredAccess()}
		api.applyAction(w, r, principal, in)
		return
	}
	if principal, call := mobileCaller(r); call == mobileCallVerified {
		if refusal := api.auth.recheckDevice(r, principal); refusal != nil {
			refusal.write(w)
			return
		}
	}
	err := api.service.DecideMergeRequest(r.Context(), conversation.MergeDecision{OwnerID: principal.Owner.ID, ConversationID: r.PathValue("id"), Number: number,
		MergeChoice: choice, IdempotencyKey: key})
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeMergeError(w, r, err)
}

func writeMergeError(w http.ResponseWriter, r *http.Request, err error) {
	write := func(status int, code, message string) {
		writeAPIError(w, status, code, conversation.MergeErrorText(err, message))
	}
	var refused *conversation.MergeRefusedError
	switch {
	case errors.Is(err, conversation.ErrMergeRequestChanged):
		write(http.StatusConflict, "merge_request_changed", "The merge request changed or its pipeline runs again")
	case errors.Is(err, conversation.ErrMergeDeciding):
		write(http.StatusConflict, "decision_in_progress", "Another decision about this merge request is being carried out")
	case errors.As(err, &refused):
		write(http.StatusConflict, "merge_refused", refusalText(refused))
	case errors.Is(err, conversation.ErrInvalidInput):
		write(http.StatusBadRequest, "invalid_request", "Choose merge, merge_delete_branch, close or return. A return needs text, the others need sha")
	case errors.Is(err, conversation.ErrMergeForbidden):
		write(http.StatusForbidden, "gitlab_forbidden", "The connected GitLab token may not change this merge request")
	case errors.Is(err, conversation.ErrMergeLimited):
		write(http.StatusTooManyRequests, "gitlab_limited", "GitLab is limiting requests right now; try again in a minute")
	default:
		writeQuestionError(w, r, "decide merge request", conversation.Message{}, err)
	}
}

func refusalText(refused *conversation.MergeRefusedError) string {
	if refused.Reason != "" {
		return refused.Reason
	}
	if refused.Action == conversation.MergeClose {
		return "GitLab did not close it"
	}
	return strings.TrimSuffix("GitLab did not merge it: "+refused.Status, ": ")
}

// pipeline lists the jobs behind an open card's pipeline as the host shows
// them now, with the findings of the failed ones. unreadable: GitLab has a
// report of the job, and it could not be read.
func (api questionAPI) pipeline(w http.ResponseWriter, r *http.Request, owner string) {
	number, known := questionNumber(w, r)
	if !known {
		return
	}
	jobs, more, err := api.service.MergeRequestPipeline(r.Context(), owner, r.PathValue("id"), number)
	switch {
	case errors.Is(err, conversation.ErrNotFound), errors.Is(err, conversation.ErrQuestionNotFound), errors.Is(err, mergerequest.ErrResourceNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", conversation.MergeErrorText(err, "Pipeline not found"))
		return
	case err != nil:
		logRequestError(r, "read merge request pipeline", err)
		writeAPIError(w, http.StatusServiceUnavailable, "gitlab_unavailable", conversation.MergeErrorText(err, "The pipeline could not be read from GitLab"))
		return
	}
	writeJSON(w, http.StatusOK, mobileview.FromPipeline(jobs, more))
}
