package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type controlledConversationService interface {
	StartControlledTurn(context.Context, string, string, conversation.ControlledTurnRequest) (conversation.ControlledTurn, error)
	ControlledTurn(context.Context, string, string, string) (conversation.ControlledTurn, error)
	StopControlledTurn(context.Context, string, string, string, conversation.StopControlledTurnRequest) (conversation.ControlledTurn, error)
	ReleaseControlledTurn(context.Context, string, string, string) (conversation.ControlledTurn, error)
	ControlledTurnResult(context.Context, string, string, string) ([]byte, error)
}

func (api conversationAPI) registerControlledTurns(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/conversations/controlled", api.authorizeControl("sessions:write", api.createControlled))
	mux.HandleFunc("PUT /v1/conversations/{id}/controlled-turns/{key}", api.authorizeControl("sessions:write", api.startControlledTurn))
	mux.HandleFunc("GET /v1/conversations/{id}/controlled-turns/{key}", api.authorizeControl("sessions:read", api.getControlledTurn))
	mux.HandleFunc("POST /v1/conversations/{id}/controlled-turns/{key}/stop", api.authorizeControl("sessions:write", api.stopControlledTurn))
	mux.HandleFunc("POST /v1/conversations/{id}/controlled-turns/{key}/release", api.authorizeControl("sessions:write", api.releaseControlledTurn))
	mux.HandleFunc("GET /v1/conversations/{id}/controlled-turns/{key}/result", api.authorizeControl("sessions:read", api.controlledTurnResult))
}

func (api conversationAPI) authorizeControl(scope string, next sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
		if !ok || strings.TrimSpace(raw) == "" {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Command service credentials are required")
			return
		}
		if _, err := r.Cookie(auth.SessionCookieName); err == nil {
			writeAPIError(w, http.StatusBadRequest, "ambiguous_credentials", "Use bearer credentials for controlled conversations")
			return
		}
		token, err := api.sessions.auth.service.AuthenticateService(r.Context(), strings.TrimSpace(raw), scope)
		if err != nil || !slices.Contains(token.Scopes, "executions:write") {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Command service credentials are required")
			return
		}
		next(w, r, auth.OwnerID)
	}
}

func (api conversationAPI) createControlled(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		SessionID string                 `json:"session_id"`
		NativeID  string                 `json:"native_conversation_id"`
		Agent     conversation.AgentSpec `json:"agent"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) == "" {
		writeAPIError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required")
		return
	}
	api.createResponse(w, r, conversation.CreateRequest{
		OwnerID: owner, IdempotencyKey: r.Header.Get("Idempotency-Key"), SessionID: input.SessionID,
		Primary: input.Agent, PrimaryNative: input.NativeID, ServiceControlled: true,
	})
}

func controlledTurnKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.PathValue("key")
	if !conversation.ValidControlledTurnKey(key) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Controlled turn key is invalid")
		return "", false
	}
	return key, true
}

func (api conversationAPI) startControlledTurn(w http.ResponseWriter, r *http.Request, owner string) {
	key, ok := controlledTurnKey(w, r)
	if !ok {
		return
	}
	var input conversation.ControlledTurnRequest
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Key = key
	turn, err := api.service.StartControlledTurn(r.Context(), owner, r.PathValue("id"), input)
	writeControlledTurn(w, r, turn, err)
}

func (api conversationAPI) getControlledTurn(w http.ResponseWriter, r *http.Request, owner string) {
	if key, ok := controlledTurnKey(w, r); ok {
		turn, err := api.service.ControlledTurn(r.Context(), owner, r.PathValue("id"), key)
		writeControlledTurn(w, r, turn, err)
	}
}

func (api conversationAPI) stopControlledTurn(w http.ResponseWriter, r *http.Request, owner string) {
	if key, ok := controlledTurnKey(w, r); ok {
		var input conversation.StopControlledTurnRequest
		if !decodeJSON(w, r, &input) {
			return
		}
		turn, err := api.service.StopControlledTurn(r.Context(), owner, r.PathValue("id"), key, input)
		writeControlledTurn(w, r, turn, err)
	}
}

func (api conversationAPI) releaseControlledTurn(w http.ResponseWriter, r *http.Request, owner string) {
	if key, ok := controlledTurnKey(w, r); ok {
		turn, err := api.service.ReleaseControlledTurn(r.Context(), owner, r.PathValue("id"), key)
		writeControlledTurn(w, r, turn, err)
	}
}

func (api conversationAPI) controlledTurnResult(w http.ResponseWriter, r *http.Request, owner string) {
	key, ok := controlledTurnKey(w, r)
	if !ok {
		return
	}
	data, err := api.service.ControlledTurnResult(r.Context(), owner, r.PathValue("id"), key)
	if err != nil {
		writeControlledError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeControlledTurn(w http.ResponseWriter, r *http.Request, turn conversation.ControlledTurn, err error) {
	if err != nil {
		writeControlledError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"turn": turn})
}

func writeControlledError(w http.ResponseWriter, r *http.Request, err error) {
	var unsupported *session.UnsupportedSelectionError
	switch {
	case errors.As(err, &unsupported):
		writeAPIError(w, http.StatusConflict, "unsupported_agent_selection", "The agent selection is unavailable")
	case errors.Is(err, conversation.ErrInvalidInput), errors.Is(err, session.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Controlled turn parameters are invalid")
	case errors.Is(err, conversation.ErrUnavailable):
		writeAPIError(w, http.StatusConflict, "conversation_not_active", "The bound conversation cannot continue")
	case errors.Is(err, conversation.ErrTurnBusy):
		writeAPIError(w, http.StatusConflict, "turn_busy", "The turn is not ready for this operation")
	case errors.Is(err, conversation.ErrTurnDeadline):
		writeAPIError(w, http.StatusConflict, "turn_deadline", "The turn deadline is invalid or elapsed")
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "idempotency_conflict", "This turn key is already bound to different inputs")
	case errors.Is(err, conversation.ErrMessageTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "message_too_large", "Input does not fit one turn")
	case errors.Is(err, appRuntime.ErrFileNotFound):
		writeAPIError(w, http.StatusNotFound, "result_missing", "The turn did not produce its result file")
	case errors.Is(err, appRuntime.ErrFileTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "result_too_large", "The result exceeded the size limit")
	case errors.Is(err, appRuntime.ErrFileChanged), errors.Is(err, appRuntime.ErrSandboxIdentityMismatch),
		errors.Is(err, session.ErrWorkspaceFileUnavailable), errors.Is(err, conversation.ErrTurnResultUnavailable),
		errors.Is(err, appRuntime.ErrUnsupportedRuntime), errors.Is(err, session.ErrNotFound):
		writeAPIError(w, http.StatusConflict, "result_unavailable", "The bound result cannot be collected")
	default:
		writeConversationError(w, r, "control conversation turn", err)
	}
}
