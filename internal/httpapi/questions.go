package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// QuestionService reads and answers the questions agents put to the user.
type QuestionService interface {
	Questions(ctx context.Context, ownerID string) (conversation.QuestionList, error)
	AnswerQuestion(context.Context, conversation.AnswerRequest) (conversation.Message, error)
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
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number <= 0 {
		writeAPIError(w, http.StatusNotFound, "not_found", "Question not found")
		return
	}
	message, err := api.service.AnswerQuestion(r.Context(), conversation.AnswerRequest{OwnerID: owner, ConversationID: r.PathValue("id"),
		Number: number, Choice: input.Choice, Text: input.Text, IdempotencyKey: key})
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, map[string]any{"message": messageJSON(message)})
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
		writeMessageError(w, r, "answer question", message, err)
	}
}
