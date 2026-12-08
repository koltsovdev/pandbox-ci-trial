package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
)

type OutputStoragePolicy interface {
	View(context.Context, string) (installation.OutputPolicy, error)
	Update(context.Context, string, int64, int64) (installation.OutputPolicy, error)
}
type outputStorageAPI struct {
	policy OutputStoragePolicy
	auth   authAPI
}

func (api outputStorageAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/settings/execution-output", api.authorize(api.get))
	mux.HandleFunc("PUT /v1/settings/execution-output", api.auth.mutation(api.authorize(api.update)))
}
func (api outputStorageAPI) authorize(next sessionHandler) http.HandlerFunc {
	return api.auth.authorizeOwnerBrowser("Storage settings", next)
}
func (api outputStorageAPI) get(w http.ResponseWriter, r *http.Request, owner string) {
	p, err := api.policy.View(r.Context(), owner)
	api.respond(w, r, p, err)
}
func (api outputStorageAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision int64 `json:"expected_revision"`
		Limit    int64 `json:"execution_output_storage_limit_bytes"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	p, err := api.policy.Update(r.Context(), owner, input.Revision, input.Limit)
	api.respond(w, r, p, err)
}
func (api outputStorageAPI) respond(w http.ResponseWriter, r *http.Request, p installation.OutputPolicy, err error) {
	switch {
	case errors.Is(err, installation.ErrOutputPolicyInvalid):
		writeAPIError(w, 400, "invalid_storage_limit", "Execution output storage limit is invalid")
	case errors.Is(err, installation.ErrOutputPolicyConflict):
		writeAPIError(w, 409, "revision_conflict", "Storage settings changed; reload before saving")
	case err != nil:
		logRequestError(r, "execution output policy", err)
		writeAPIError(w, 503, "storage_policy_unavailable", "Execution output storage settings are unavailable")
	default:
		writeJSON(w, 200, map[string]any{"policy": p})
	}
}
