package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

type apiConnectionProfiles interface {
	UpdateProfileAPIConnectionsCAS(context.Context, string, string, int64, []string) (environment.Profile, error)
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
	EnvironmentProfile(context.Context, string, string) (environment.Profile, error)
}
type apiConnectionAPI struct {
	service     *apiconnections.Service
	profiles    apiConnectionProfiles
	profileView profileAPI
	auth        authAPI
	invalidate  func(string)
}

func (a apiConnectionAPI) register(mux routes) {
	mux.HandleFunc("GET /api/v1/api-connections", ownerOrMobile(a.auth.requireOwner(a.list), a.listForDevice))
	mux.HandleFunc("POST /api/v1/api-connections", a.mutation(a.save))
	mux.HandleFunc("PUT /api/v1/api-connections/{id}", a.mutation(a.save))
	mux.HandleFunc("DELETE /api/v1/api-connections/{id}", a.mutation(a.remove))
	mux.HandleFunc("DELETE /api/v1/api-connections/{id}/token", a.mutation(a.disconnect))
	if a.profiles != nil {
		mux.HandleFunc("PUT /api/v1/environment-profiles/{id}/api-connections", a.auth.ownerBrowserMutationOrMobile(a.assign))
	}
}
func (a apiConnectionAPI) mutation(next principalHandler) http.HandlerFunc {
	return a.auth.ownerBrowserMutation(next)
}
func (a apiConnectionAPI) list(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	all, err := a.service.List(r.Context())
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"api_connections": all})
}

// listForDevice gives a device what it needs to choose connections for an
// environment: ids and names.
func (a apiConnectionAPI) listForDevice(w http.ResponseWriter, r *http.Request, _ string) {
	all, err := a.service.List(r.Context())
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_connections": mobileview.FromAPIConnections(all)})
}

// The JSON form of the largest valid connection edit, with room for escaping.
const maxAPIConnectionInputBytes = 256 << 10

func (a apiConnectionAPI) save(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var input struct {
		apiconnections.Input
		connectionMembership
	}
	if !decodeJSONLimit(w, r, &input, maxAPIConnectionInputBytes) {
		return
	}
	plan, err := a.planAssignments(r.Context(), p.Owner.ID, r.PathValue("id"), input.connectionMembership)
	if err != nil {
		a.failure(w, err)
		return
	}
	c, err := a.service.Save(r.Context(), r.PathValue("id"), input.Input)
	if err != nil {
		a.failure(w, err)
		return
	}
	if err := a.applyAssignments(r.Context(), p.Owner.ID, c.ID, plan); err != nil {
		a.failure(w, err)
		return
	}
	status := 200
	if r.Method == http.MethodPost {
		status = 201
	}
	writeJSON(w, status, map[string]any{"api_connection": c})
}
func (a apiConnectionAPI) remove(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := a.service.Delete(r.Context(), r.PathValue("id"), input.ExpectedRevision); err != nil {
		a.failure(w, err)
		return
	}
	w.WriteHeader(204)
}
func (a apiConnectionAPI) disconnect(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	c, err := a.service.Disconnect(r.Context(), r.PathValue("id"), input.ExpectedRevision)
	if err != nil {
		a.failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_connection": c})
}

func (a apiConnectionAPI) assign(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	// Default belongs to every sandbox without a choice; a device only reads it.
	if _, call := mobileCaller(r); call == mobileCallVerified && r.PathValue("id") == environment.DefaultProfileID {
		writeAPIError(w, http.StatusForbidden, "default_profile_read_only", "The Default environment is changed in the browser")
		return
	}
	var input struct {
		ExpectedRevision int64    `json:"expected_revision"`
		IDs              []string `json:"api_connection_ids"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	ids, err := a.liveAssignments(r.Context(), input.IDs)
	if err != nil {
		a.failure(w, err)
		return
	}
	if p.Device != nil {
		if refusal := a.auth.recheckDevice(r, p); refusal != nil {
			refusal.write(w)
			return
		}
	}
	// Deleted IDs confer no access and are pruned on assignment writes.
	profile, err := a.profiles.UpdateProfileAPIConnectionsCAS(r.Context(), p.Owner.ID, r.PathValue("id"), input.ExpectedRevision, ids)
	if err != nil {
		a.failure(w, err)
		return
	}
	a.service.RecordAssignment(profile.ID, profile.APIConnectionsRevision)
	if a.invalidate != nil {
		a.invalidate(p.Owner.ID)
	}
	a.profileView.writeProfile(w, r, p.Owner.ID, profile, nil, http.StatusOK)
}
func (a apiConnectionAPI) failure(w http.ResponseWriter, err error) {
	var assignment *profileAssignmentError
	if errors.As(err, &assignment) {
		status := http.StatusServiceUnavailable
		if errors.Is(err, apiconnections.ErrInvalid) {
			status = http.StatusBadRequest
		}
		if errors.Is(err, environment.ErrProfileConflict) {
			status = http.StatusConflict
		}
		code := "api_assignment_rejected"
		if assignment.committed {
			code = "api_assignment_failed"
		}
		writeAPIError(w, status, code, assignment.Error())
		return
	}
	switch {
	case errors.Is(err, apiconnections.ErrInvalid):
		writeAPIError(w, 400, "invalid_api_connection", "Check Name, HTTPS Service URL, Token and Documentation (maximum 32 KiB); select at most eight connections")
	case errors.Is(err, apiconnections.ErrNotFound):
		writeAPIError(w, 404, "api_connection_not_found", "API connection was not found")
	case errors.Is(err, apiconnections.ErrConflict), errors.Is(err, environment.ErrProfileConflict):
		writeAPIError(w, 409, "api_connection_conflict", "Settings changed; reload before saving")
	default:
		writeAPIError(w, 503, "api_connections_unavailable", "API connection settings are unavailable")
	}
}
