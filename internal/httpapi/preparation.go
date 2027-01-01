package httpapi

import (
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type preparationAPI struct {
	catalogConfig tools.ServiceConfig
	store         tools.PreparationStatusReader
	sessions      sessionAPI
}

func (api preparationAPI) register(mux routes) {
	mux.HandleFunc("GET /v1/preparation", api.sessions.authorize("sessions:read", api.get))
}

func (api preparationAPI) get(w http.ResponseWriter, r *http.Request, owner string) {
	status, err := tools.ReadPreparationStatus(r.Context(), api.store, api.catalogConfig)
	if err != nil {
		logRequestError(r, "preparation status", err)
		writeAPIError(w, http.StatusServiceUnavailable, "preparation_unavailable", "Preparation state could not be observed")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		if api.sessions.workspace != nil {
			api.sessions.workspace.PreparationRead(owner, status)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, mobileview.FromPreparation(status))
		return
	}
	writeJSON(w, http.StatusOK, status)
}
