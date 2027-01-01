package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type WorkspaceLimitsService interface {
	WorkspaceLimits(context.Context) (appRuntime.WorkspaceLimitsState, error)
	SaveWorkspaceLimits(context.Context, int64, int, int64) (appRuntime.WorkspaceLimitsState, error)
	ReapplyWorkspaceLimits(context.Context, int64) (appRuntime.WorkspaceLimitsState, error)
}

type workspaceLimitsAPI struct {
	service WorkspaceLimitsService
	auth    authAPI
}

func (api workspaceLimitsAPI) register(mux routes) {
	const path = "/v1/settings/sandbox-limits"
	const label = "Sandbox limits settings"
	mux.HandleFunc("GET "+path, api.auth.authorizeOwnerBrowserOrMobile(label, api.read))
	mux.HandleFunc("PUT "+path, api.auth.mutation(api.auth.authorizeOwnerBrowser(label, api.save)))
	mux.HandleFunc("POST "+path+"/reapply", api.auth.mutation(api.auth.authorizeOwnerBrowser(label, api.reapply)))
}

func (api workspaceLimitsAPI) read(w http.ResponseWriter, r *http.Request, _ string) {
	state, err := api.service.WorkspaceLimits(r.Context())
	if _, call := mobileCaller(r); call == mobileCallVerified && err == nil {
		writeJSON(w, http.StatusOK, mobileview.FromSandboxLimits(state))
		return
	}
	respondWorkspaceLimits(w, r, state, err)
}

func (api workspaceLimitsAPI) save(w http.ResponseWriter, r *http.Request, _ string) {
	var input struct {
		Revision   *int64 `json:"expected_revision"`
		CPUPercent *int   `json:"cpu_percent"`
		MemoryGB   *int64 `json:"memory_gb"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.CPUPercent == nil || input.MemoryGB == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision, cpu_percent and memory_gb are required")
		return
	}
	state, err := api.service.SaveWorkspaceLimits(r.Context(), *input.Revision, *input.CPUPercent, *input.MemoryGB)
	respondWorkspaceLimits(w, r, state, err)
}

func (api workspaceLimitsAPI) reapply(w http.ResponseWriter, r *http.Request, _ string) {
	var input struct {
		Revision *int64 `json:"expected_revision"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
		return
	}
	state, err := api.service.ReapplyWorkspaceLimits(r.Context(), *input.Revision)
	respondWorkspaceLimits(w, r, state, err)
}

func respondWorkspaceLimits(w http.ResponseWriter, r *http.Request, state appRuntime.WorkspaceLimitsState, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, state)
	case errors.Is(err, appRuntime.ErrInvalidWorkspaceLimits):
		writeAPIError(w, http.StatusBadRequest, "invalid_sandbox_limits", "Choose CPU from 10% to 100% in steps of 10 and a whole number of GB within Engine memory.")
	case errors.Is(err, appRuntime.ErrWorkspaceCapacityUnknown):
		writeAPIError(w, http.StatusServiceUnavailable, "engine_capacity_unknown", "Docker Engine capacity is unknown. Refresh before applying limits.")
	case errors.Is(err, appRuntime.ErrWorkspaceLimitConflict):
		writeAPIError(w, http.StatusConflict, "revision_conflict", "Sandbox limits changed in another session. Review the saved limits.")
	case errors.Is(err, appRuntime.ErrWorkspaceLimitsUnset):
		writeAPIError(w, http.StatusConflict, "sandbox_limits_unset", "Save sandbox limits before reapplying them.")
	case errors.Is(err, appRuntime.ErrWorkspaceLimitsAutomatic):
		writeAPIError(w, http.StatusConflict, "sandbox_limits_automatic", "The shared resource pool sets sandbox limits automatically. Saved limits were not changed.")
	default:
		logRequestError(r, "sandbox limits", err)
		writeAPIError(w, http.StatusServiceUnavailable, "sandbox_limits_unavailable", "Sandbox limits could not be confirmed.")
	}
}
