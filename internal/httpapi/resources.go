package httpapi

import (
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type resourceAPI struct {
	service  *resources.Service
	sessions sessionAPI
	feed     *statisticsFeed
	latest   *latestReadings // with feed
}

func (api resourceAPI) register(mux routes) {
	if api.feed != nil {
		mux.HandleFunc("GET /v1/sessions/{id}/resources/events", api.sessions.auth.authorizeOwnerBrowserOrMobile("Sandbox resources", api.events))
		mux.HandleFunc("GET /v1/settings/statistics/events", api.sessions.auth.authorizeOwnerBrowserOrMobile("Statistics", api.readings))
	}
	mux.HandleFunc("GET /v1/resources/current", api.sessions.authorize("resources:read", api.current))
	mux.HandleFunc("GET /v1/resources/history", api.sessions.authorize("resources:read", api.history))
	mux.HandleFunc("GET /v1/settings/statistics", api.sessions.auth.authorizeOwnerBrowserOrMobile("Statistics", api.statistics))
}

func (api resourceAPI) current(w http.ResponseWriter, r *http.Request, _ string) {
	snapshot, err := api.service.Current(r.Context())
	if err != nil {
		logRequestError(r, "read current resources", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Resource usage is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resources": snapshot})
}

func (api resourceAPI) history(w http.ResponseWriter, r *http.Request, _ string) {
	samples, err := api.service.History(r.Context())
	if err != nil {
		logRequestError(r, "read resource history", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Resource history is unavailable")
		return
	}
	if samples == nil {
		samples = []appRuntime.ResourceSnapshot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples})
}

func (api resourceAPI) statistics(w http.ResponseWriter, r *http.Request, owner string) {
	query := r.URL.Query()
	period, ok := resources.ParseRange(query.Get("range"))
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Statistics range must be 1h, 6h, 24h, 7d or 30d")
		return
	}
	stats, err := api.service.Statistics(r.Context(), owner, query.Get("sandbox"), period)
	if err != nil {
		logRequestError(r, "read statistics", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Statistics are unavailable")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		writeJSON(w, http.StatusOK, mobileview.FromGraphs(stats))
		return
	}
	writeJSON(w, http.StatusOK, stats)
}
