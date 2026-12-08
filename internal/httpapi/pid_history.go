package httpapi

import (
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
)

type pidHistoryAPI struct {
	history  *observability.PIDHistory
	sessions sessionAPI
}

func (api pidHistoryAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/sessions/{id}/metrics/pids", api.sessions.authorize("sessions:read", api.list))
}

func (api pidHistoryAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	if window := r.URL.Query().Get("window"); window != "" && window != "3h" {
		writeAPIError(w, http.StatusBadRequest, "invalid_window", "PID history window must be 3h")
		return
	}
	record, err := api.sessions.service.Get(r.Context(), ownerID, r.PathValue("id"))
	if err != nil || record.Status == session.StateDeleted {
		writeAPIError(w, http.StatusNotFound, "not_found", "Sandbox not found")
		return
	}
	samples, err := api.history.History(r.Context(), r.PathValue("id"), time.Now().UTC().Add(-observability.PIDHistoryWindow))
	if err != nil {
		logRequestError(r, "list sandbox PID history", err)
		writeAPIError(w, http.StatusServiceUnavailable, "metrics_unavailable", "Sandbox process history is temporarily unavailable")
		return
	}
	if samples == nil {
		samples = []observability.PIDSample{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples, "window_seconds": int(observability.PIDHistoryWindow.Seconds())})
}
