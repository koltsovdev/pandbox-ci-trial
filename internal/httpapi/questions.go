package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// QuestionService reads and answers the questions agents put to the user.
type QuestionService interface {
	Questions(ctx context.Context, ownerID string) (conversation.QuestionList, error)
	AnswerQuestion(context.Context, conversation.AnswerRequest) (conversation.Message, error)
	DecideMergeRequest(context.Context, conversation.MergeDecision) error
	MergeRequestPipeline(ctx context.Context, ownerID, conversationID string, number int64) (jobs []gitlab.PipelineJob, more bool, err error)
}

// questionAPI serves the Questions page. Only the owner's browser session
// reaches it: a service credential cannot decide for the user.
type questionAPI struct {
	service QuestionService
	auth    authAPI
}

func (api questionAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/questions", api.auth.authorizeOwnerBrowser("Questions", api.list))
	mux.HandleFunc("POST /v1/conversations/{id}/questions/{number}/answer", api.auth.mutation(api.auth.authorizeOwnerBrowser("Questions", api.answer)))
	mux.HandleFunc("POST /v1/conversations/{id}/merge-requests/{number}/decision", api.auth.mutation(api.auth.authorizeOwnerBrowser("Questions", api.decide)))
	mux.HandleFunc("GET /v1/conversations/{id}/merge-requests/{number}/pipeline", api.auth.authorizeOwnerBrowser("Questions", api.pipeline))
}

func (api questionAPI) list(w http.ResponseWriter, r *http.Request, owner string) {
	list, err := api.service.Questions(r.Context(), owner)
	if err != nil {
		logRequestError(r, "list questions", err)
		writeAPIError(w, http.StatusServiceUnavailable, "questions_unavailable", "Questions are unavailable")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// answer admits the user's decision as a message to the agent: 202 with
// that message, 409 question_closed once the question has an outcome.
func (api questionAPI) answer(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Choice int    `json:"choice"`
		Text   string `json:"text"`
	}
	if !decodeJSON(w, r, &input) {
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
	message, err := api.service.AnswerQuestion(r.Context(), conversation.AnswerRequest{OwnerID: owner, ConversationID: r.PathValue("id"),
		Number: number, Choice: input.Choice, Text: input.Text, IdempotencyKey: key})
	if err == nil {
		writeJSON(w, http.StatusAccepted, map[string]any{"message": messageJSON(message)})
		return
	}
	writeQuestionError(w, r, "answer question", message, err)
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
	switch {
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
// answer comes once GitLab has shown the result.
func (api questionAPI) decide(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Action string `json:"action"`
		SHA    string `json:"sha"`
		Text   string `json:"text"`
	}
	if !decodeJSON(w, r, &input) {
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
	err := api.service.DecideMergeRequest(r.Context(), conversation.MergeDecision{OwnerID: owner, ConversationID: r.PathValue("id"), Number: number,
		MergeChoice: conversation.MergeChoice{Action: input.Action, SHA: input.SHA, Text: input.Text}, IdempotencyKey: key})
	var refused *conversation.MergeRefusedError
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, conversation.ErrMergeRequestChanged):
		writeAPIError(w, http.StatusConflict, "merge_request_changed", "The merge request changed or its pipeline runs again")
	case errors.Is(err, conversation.ErrMergeDeciding):
		writeAPIError(w, http.StatusConflict, "decision_in_progress", "Another decision about this merge request is being carried out")
	case errors.As(err, &refused):
		writeAPIError(w, http.StatusConflict, "merge_refused", refusalText(refused))
	case errors.Is(err, conversation.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Choose merge, merge_delete_branch, close or return. A return needs text, the others need sha")
	case errors.Is(err, conversation.ErrMergeForbidden):
		writeAPIError(w, http.StatusForbidden, "gitlab_forbidden", "The connected GitLab token may not change this merge request")
	case errors.Is(err, conversation.ErrMergeLimited):
		writeAPIError(w, http.StatusTooManyRequests, "gitlab_limited", "GitLab is limiting requests right now; try again in a minute")
	default:
		writeQuestionError(w, r, "decide merge request", conversation.Message{}, err)
	}
}

func refusalText(refused *conversation.MergeRefusedError) string {
	if refused.Action == conversation.MergeClose {
		return "GitLab did not close it"
	}
	return strings.TrimSuffix("GitLab did not merge it: "+refused.Status, ": ")
}

// pipeline lists the jobs behind an open card's pipeline as GitLab shows
// them now, with the findings of the failed ones. unreadable: GitLab has a
// report of the job, and it could not be read.
func (api questionAPI) pipeline(w http.ResponseWriter, r *http.Request, owner string) {
	number, known := questionNumber(w, r)
	if !known {
		return
	}
	jobs, more, err := api.service.MergeRequestPipeline(r.Context(), owner, r.PathValue("id"), number)
	switch {
	case errors.Is(err, conversation.ErrNotFound), errors.Is(err, conversation.ErrQuestionNotFound), errors.Is(err, gitlab.ErrResourceNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Pipeline not found")
		return
	case err != nil:
		logRequestError(r, "read merge request pipeline", err)
		writeAPIError(w, http.StatusServiceUnavailable, "gitlab_unavailable", "The pipeline could not be read from GitLab")
		return
	}
	type finding struct {
		Severity    string `json:"severity"`
		Description string `json:"description"`
		Path        string `json:"path"`
		Line        int    `json:"line,omitempty"`
		URL         string `json:"url,omitempty"`
	}
	type codeQuality struct {
		Unreadable bool      `json:"unreadable"`
		Findings   []finding `json:"findings"`
		More       int       `json:"more"`
	}
	type job struct {
		Name     string `json:"name"`
		Stage    string `json:"stage"`
		Status   string `json:"status"`
		URL      string `json:"url"`
		Optional bool   `json:"optional"`
		Seconds  int    `json:"seconds"`
		Runs     int    `json:"runs"`

		CodeQuality *codeQuality `json:"code_quality,omitempty"`
	}
	list := make([]job, 0, len(jobs))
	for _, one := range jobs {
		item := job{Name: one.Name, Stage: one.Stage, Status: one.Status, URL: one.URL, Optional: one.Optional, Seconds: int(one.Duration.Seconds()), Runs: one.Runs}
		if report := one.CodeQuality; report != nil {
			item.CodeQuality = &codeQuality{Unreadable: report.Unreadable, Findings: make([]finding, 0, len(report.Findings)), More: report.More}
			for _, found := range report.Findings {
				item.CodeQuality.Findings = append(item.CodeQuality.Findings, finding(found))
			}
		}
		list = append(list, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": list, "more": more})
}
