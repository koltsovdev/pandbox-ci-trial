package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func (api sessionAPI) instance(w http.ResponseWriter, r *http.Request, _ string) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	id, err := api.service.InstallationID(ctx)
	if err != nil || id == "" {
		logRequestError(r, "read installation identity", err)
		writeAPIError(w, http.StatusServiceUnavailable, "instance_unavailable", "Installation identity is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"installation_id": id})
}

func (api sessionAPI) updateAgentSelection(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Selection        *session.AgentSelection `json:"agent_selection"`
		ExpectedRevision *int64                  `json:"expected_revision"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Selection == nil || input.ExpectedRevision == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Complete selection and expected revision are required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	record, err := api.service.UpdateAgentSelection(ctx, ownerID, r.PathValue("id"), *input.Selection, *input.ExpectedRevision)
	if writeUnsupportedSelection(w, err) {
		return
	}
	switch {
	case errors.Is(err, session.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Agent selection is invalid")
	case errors.Is(err, session.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "Session not found")
	case errors.Is(err, session.ErrSelectionConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": "agent_selection_conflict", "message": "Agent selection changed or the session is closing"}, "session": record, "current_revision": record.AgentSelectionRevision})
	case err != nil:
		logRequestError(r, "update agent selection", err)
		writeAPIError(w, http.StatusServiceUnavailable, "agent_selection_unavailable", "Agent selection could not be updated")
	default:
		if api.workspace != nil {
			api.workspace.Invalidate(ownerID)
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": record})
	}
}
