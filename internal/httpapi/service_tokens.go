package httpapi

import (
	"net/http"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

// The tokens of the Pandbox API. A device sees and revokes them; only a browser
// issues one.
func (a authAPI) registerServiceTokens(mux routes) {
	mux.HandleFunc("GET /api/v1/service-tokens", a.ownerOrDevice(a.requireOwner(a.listServiceTokens), a.listServiceTokensForDevice))
	mux.HandleFunc("POST /api/v1/service-tokens", a.mutation(a.requireTokenActionFresh(a.createServiceToken)))
	mux.HandleFunc("DELETE /api/v1/service-tokens/{id}", a.ownerOrDevice(a.mutation(a.requireOwner(a.revokeServiceToken)), a.revokeServiceToken))
}

func (a authAPI) listServiceTokens(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	tokens, ok := a.savedServiceTokens(w, r)
	if !ok {
		return
	}
	if tokens == nil {
		tokens = []auth.ServiceToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"service_tokens": tokens})
}

// listServiceTokensForDevice leaves out the revoked tokens.
func (a authAPI) listServiceTokensForDevice(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	if tokens, ok := a.savedServiceTokens(w, r); ok {
		writeJSON(w, http.StatusOK, map[string]any{"service_tokens": mobileview.FromServiceTokens(tokens)})
	}
}

func (a authAPI) savedServiceTokens(w http.ResponseWriter, r *http.Request) ([]auth.ServiceToken, bool) {
	tokens, err := a.service.ListServiceTokens(r.Context())
	if err != nil {
		logRequestError(r, "list service tokens", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not list service tokens")
	}
	return tokens, err == nil
}

func (a authAPI) createServiceToken(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	var input struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	record, token, err := a.service.CreateServiceToken(r.Context(), input.Name, input.Scopes)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{"service_token": record, "token": token})
}

// revokeServiceToken checks a device again right before the write. A token
// that is revoked already, or is not there, is answered as a revoked one.
func (a authAPI) revokeServiceToken(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	if writeDeviceRefusal(w, a.deviceMayWrite(r)(r.Context())) {
		return
	}
	if err := a.service.RevokeServiceToken(r.Context(), r.PathValue("id")); err != nil {
		logRequestError(r, "revoke service token", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not revoke service token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
