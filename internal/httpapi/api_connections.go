package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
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
	mux.HandleFunc("POST /api/v1/api-connections", a.auth.ownerBrowserMutationOrMobile(a.save))
	mux.HandleFunc("PUT /api/v1/api-connections/{id}", a.auth.ownerBrowserMutationOrMobile(a.save))
	mux.HandleFunc("DELETE /api/v1/api-connections/{id}", a.auth.ownerBrowserMutationOrMobile(a.remove))
	mux.HandleFunc("DELETE /api/v1/api-connections/{id}/token", a.auth.ownerBrowserMutationOrMobile(a.disconnect))
	if a.profiles != nil {
		mux.HandleFunc("PUT /api/v1/environment-profiles/{id}/api-connections", a.auth.ownerBrowserMutationOrMobile(a.assign))
	}
}
func (a apiConnectionAPI) list(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	all, err := a.service.List(r.Context())
	if err != nil {
		a.failure(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"api_connections": all})
}

// listForDevice gives a device the page of the connections, without anything of
// a token but whether one is saved.
func (a apiConnectionAPI) listForDevice(w http.ResponseWriter, r *http.Request, _ string) {
	all, err := a.service.List(r.Context())
	if err != nil {
		a.failure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_connections": mobileview.FromAPIConnections(all)})
}

// The JSON form of the largest valid connection edit, with room for escaping.
const maxAPIConnectionInputBytes = 256 << 10

func (a apiConnectionAPI) save(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var input struct {
		apiconnections.Input
		// Documentation takes the place of Input's, to tell an absent one from an
		// empty one.
		Documentation *string `json:"documentation"`
		connectionMembership
	}
	if !decodeJSONLimit(w, r, &input, maxAPIConnectionInputBytes) {
		return
	}
	if p.Device != nil && input.connectionMembership.refuseDevice(w) {
		return
	}
	if input.Documentation != nil {
		input.Input.Documentation = *input.Documentation
	} else if p.Device != nil {
		// The former text is kept nowhere, so a device erases it only by an
		// empty one.
		a.failure(w, r, apiconnections.ErrInvalid)
		return
	}
	plan, err := a.planAssignments(r.Context(), p.Owner.ID, r.PathValue("id"), input.connectionMembership)
	if err != nil {
		a.failure(w, r, err)
		return
	}
	c, err := a.service.Save(r.Context(), r.PathValue("id"), input.Input, a.deviceChecks(r, p)...)
	if writeoutcome.MayHaveSaved(err) {
		journalChange(w, c.ID, err == nil)
	}
	if err != nil {
		a.failure(w, r, err)
		return
	}
	if err := a.applyAssignments(r.Context(), p.Owner.ID, c.ID, plan, a.auth.deviceMayWrite(r)); err != nil {
		a.failure(w, r, err)
		return
	}
	status := 200
	if r.Method == http.MethodPost {
		status = 201
	}
	a.respond(w, p, status, c)
}

// respond shows a saved connection as its reader's list does.
func (a apiConnectionAPI) respond(w http.ResponseWriter, p auth.Principal, status int, c apiconnections.Connection) {
	var view any = c
	if p.Device != nil {
		view = mobileview.FromAPIConnection(c)
	}
	writeJSON(w, status, map[string]any{"api_connection": view})
}

// deviceChecks are none for a browser, which keeps its own rules.
func (a apiConnectionAPI) deviceChecks(r *http.Request, p auth.Principal) []apiconnections.DeviceCheck {
	if p.Device == nil {
		return nil
	}
	return []apiconnections.DeviceCheck{a.auth.deviceMayWrite(r)}
}

func (a apiConnectionAPI) remove(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !a.auth.decodeChange(w, r, &input) {
		return
	}
	if err := a.service.Delete(r.Context(), r.PathValue("id"), input.ExpectedRevision, a.deviceChecks(r, p)...); err != nil {
		a.failure(w, r, err)
		return
	}
	w.WriteHeader(204)
}
func (a apiConnectionAPI) disconnect(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !a.auth.decodeChange(w, r, &input) {
		return
	}
	c, err := a.service.Disconnect(r.Context(), r.PathValue("id"), input.ExpectedRevision, a.deviceChecks(r, p)...)
	if err != nil {
		a.failure(w, r, err)
		return
	}
	a.respond(w, p, http.StatusOK, c)
}

func (a apiConnectionAPI) assign(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	// Default belongs to every sandbox without a choice; a device only reads it.
	if _, call := mobileCaller(r); call == mobileCallVerified && r.PathValue("id") == environment.DefaultProfileID {
		refuseDefaultProfile(w)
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
		a.failure(w, r, err)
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
	// A write whose result is unknown is told of too: it only asks to read again.
	if a.invalidate != nil && writeoutcome.MayHaveSaved(err) {
		a.invalidate(p.Owner.ID)
	}
	if err != nil {
		a.failure(w, r, err)
		return
	}
	a.service.RecordAssignment(profile.ID, profile.APIConnectionsRevision)
	a.profileView.writeProfile(w, r, p.Owner.ID, profile, nil, http.StatusOK)
}
func (a apiConnectionAPI) failure(w http.ResponseWriter, r *http.Request, err error) {
	var assignment *profileAssignmentError
	assigning := errors.As(err, &assignment)
	// A device whose sign-in ended between two writes is signed out. One that
	// could not be checked then has to learn that the connection is saved.
	if refusal, ok := errors.AsType[deviceRefusal](err); ok && (refusal.signedOut() || !assigning) {
		refusal.write(w)
		return
	}
	if assigning {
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
		if status == http.StatusServiceUnavailable {
			logRequestError(r, "assign API connection", err)
		}
		writeAPIError(w, status, code, assignment.Error())
		return
	}
	switch {
	case errors.Is(err, apiconnections.ErrInvalid):
		writeAPIError(w, 400, "invalid_api_connection", "Check Name, HTTPS Service URL, Token and Documentation (maximum 32 KiB); select at most eight connections")
	case errors.Is(err, apiconnections.ErrTokenRequired):
		writeAPIError(w, 400, "token_required", "Enter the token for this Service URL")
	case errors.Is(err, apiconnections.ErrNotFound):
		writeAPIError(w, 404, "api_connection_not_found", "API connection was not found")
	case errors.Is(err, apiconnections.ErrConflict), errors.Is(err, environment.ErrProfileConflict):
		writeAPIError(w, 409, "api_connection_conflict", "Settings changed; reload before saving")
	default:
		logRequestError(r, "API connections", err)
		writeAPIError(w, 503, "api_connections_unavailable", "API connection settings are unavailable")
	}
}
