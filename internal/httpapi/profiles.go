package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type ProfileRepository interface {
	CreateEnvironmentProfile(context.Context, environment.Profile) error
	EnvironmentProfile(context.Context, string, string) (environment.Profile, error)
	ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error)
	UpdateEnvironmentProfileCAS(context.Context, string, string, int64, string, environment.Definition, time.Time) (environment.Profile, error)
	ArchiveEnvironmentProfileCAS(context.Context, string, string, int64, time.Time) error
	DiscardEnvironmentCandidateCAS(context.Context, string, string, int64, time.Time) (environment.Profile, error)
	RequestEnvironmentRetryCAS(context.Context, string, string, int64, string, tools.ServiceConfig, time.Time) (environment.Profile, error)
}

type profileAPI struct {
	store         ProfileRepository
	catalogConfig tools.ServiceConfig
	sessions      sessionAPI
}

func (api profileAPI) register(mux routes) {
	mux.HandleFunc("GET /v1/environment-profiles", api.sessions.authorize("sessions:read", api.list))
	mux.HandleFunc("POST /v1/environment-profiles", api.sessions.authorize("sessions:write", api.create))
	mux.HandleFunc("GET /v1/environment-profiles/{id}", api.sessions.authorize("sessions:read", api.get))
	mux.HandleFunc("PUT /v1/environment-profiles/{id}", api.sessions.authorize("sessions:write", api.update))
	mux.HandleFunc("DELETE /v1/environment-profiles/{id}", api.sessions.authorize("sessions:write", api.archive))
	mux.HandleFunc("POST /v1/environment-profiles/{id}/retry", api.sessions.authorize("sessions:write", api.retry))
	mux.HandleFunc("DELETE /v1/environment-profiles/{id}/candidate", api.sessions.authorize("sessions:write", api.discardCandidate))
}

// decodeChange reads the body of a change. The owner may have revoked the
// device meanwhile, so it is checked again before anything is written.
func (api profileAPI) decodeChange(w http.ResponseWriter, r *http.Request, input any) bool {
	if !decodeJSON(w, r, input) {
		return false
	}
	if principal, call := mobileCaller(r); call == mobileCallVerified {
		if refusal := api.sessions.auth.recheckDevice(r, principal); refusal != nil {
			refusal.write(w)
			return false
		}
	}
	return true
}

func (api profileAPI) retry(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		ExpectedRevision    int64  `json:"expected_revision"`
		ExpectedPreparation string `json:"expected_preparation"`
	}
	if !api.decodeChange(w, r, &input) {
		return
	}
	profile, err := api.store.RequestEnvironmentRetryCAS(r.Context(), ownerID, r.PathValue("id"), input.ExpectedRevision, input.ExpectedPreparation, api.catalogConfig, time.Now().UTC())
	api.writeProfile(w, r, ownerID, profile, err, http.StatusAccepted)
}

func (api profileAPI) list(w http.ResponseWriter, r *http.Request, ownerID string) {
	profiles, err := api.store.ListEnvironmentProfiles(r.Context(), ownerID)
	if err != nil {
		logRequestError(r, "list environment profiles", err)
		writeAPIError(w, http.StatusServiceUnavailable, "profiles_unavailable", "Environment profiles are unavailable")
		return
	}
	now := time.Now().UTC()
	profiles, err = api.projectFor(r, ownerID, profiles, now)
	if err != nil {
		logRequestError(r, "project profile preparation", err)
		writeAPIError(w, 503, "profiles_unavailable", "Environment preparation could not be observed")
		return
	}
	for i := range profiles {
		profiles[i] = profiles[i].PublicAt(now)
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		views := []mobileview.Profile{}
		for _, profile := range profiles {
			if mobileview.Visible(profile) {
				views = append(views, mobileview.FromProfile(profile))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": views, "server_time": now})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles, "server_time": now})
}

func (api profileAPI) get(w http.ResponseWriter, r *http.Request, ownerID string) {
	profile, err := api.store.EnvironmentProfile(r.Context(), ownerID, r.PathValue("id"))
	api.writeProfile(w, r, ownerID, profile, err, http.StatusOK)
}

func (api profileAPI) create(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		Name       string                   `json:"name"`
		Definition profileDefinitionRequest `json:"definition"`
	}
	if !api.decodeChange(w, r, &input) {
		return
	}
	name, err := environment.NormalizeName(input.Name)
	if err == nil {
		err = input.Definition.Validate()
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_profile", err.Error())
		return
	}
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		logRequestError(r, "create profile ID", err)
		writeAPIError(w, http.StatusServiceUnavailable, "profiles_unavailable", "Environment profile could not be created")
		return
	}
	now := time.Now().UTC()
	profile := environment.Profile{ID: "profile-" + hex.EncodeToString(bytes), OwnerID: ownerID, Active: true, Name: name, Revision: 1, Definition: input.Definition.Definition, Status: "preparing", CreatedAt: now, UpdatedAt: now}
	err = api.store.CreateEnvironmentProfile(r.Context(), profile)
	api.writeProfile(w, r, ownerID, profile, err, http.StatusCreated)
}

func (api profileAPI) update(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		ExpectedRevision int64                    `json:"expected_revision"`
		Name             string                   `json:"name"`
		Definition       profileDefinitionRequest `json:"definition"`
	}
	if !api.decodeChange(w, r, &input) {
		return
	}
	if _, err := environment.NormalizeName(input.Name); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_profile", err.Error())
		return
	}
	if err := input.Definition.Validate(); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_profile", err.Error())
		return
	}
	profile, err := api.store.UpdateEnvironmentProfileCAS(r.Context(), ownerID, r.PathValue("id"), input.ExpectedRevision, input.Name, input.Definition.Definition, time.Now().UTC())
	api.writeProfile(w, r, ownerID, profile, err, http.StatusOK)
}

// discardCandidate removes a pending definition edit; the live definition
// keeps serving. Saving the live definition is a presentation edit instead.
func (api profileAPI) discardCandidate(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !api.decodeChange(w, r, &input) {
		return
	}
	profile, err := api.store.DiscardEnvironmentCandidateCAS(r.Context(), ownerID, r.PathValue("id"), input.ExpectedRevision, time.Now().UTC())
	api.writeProfile(w, r, ownerID, profile, err, http.StatusOK)
}

func (api profileAPI) archive(w http.ResponseWriter, r *http.Request, ownerID string) {
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !api.decodeChange(w, r, &input) {
		return
	}
	err := api.store.ArchiveEnvironmentProfileCAS(r.Context(), ownerID, r.PathValue("id"), input.ExpectedRevision, time.Now().UTC())
	if err != nil {
		api.writeProfile(w, r, ownerID, environment.Profile{}, err, http.StatusNoContent)
		return
	}
	if api.sessions.workspace != nil {
		api.sessions.workspace.Invalidate(ownerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api profileAPI) writeProfile(w http.ResponseWriter, r *http.Request, viewerID string, profile environment.Profile, err error, success int) {
	switch {
	case errors.Is(err, environment.ErrProfileNotFound):
		writeAPIError(w, http.StatusNotFound, "profile_not_found", "Environment profile was not found")
	case errors.Is(err, environment.ErrProfileNameTaken):
		writeAPIError(w, http.StatusConflict, "profile_name_taken", "An active profile already uses this name")
	case errors.Is(err, environment.ErrProfileConflict):
		writeAPIError(w, http.StatusConflict, "profile_revision_conflict", "Environment profile changed; reload its current revision")
	case err != nil:
		logRequestError(r, "write environment profile", err)
		writeAPIError(w, http.StatusServiceUnavailable, "profiles_unavailable", "Environment profile could not be saved")
	default:
		if r.Method != http.MethodGet && api.sessions.workspace != nil {
			api.sessions.workspace.Invalidate(profile.OwnerID)
		}
		now := time.Now().UTC()
		profiles, projectionErr := api.projectFor(r, viewerID, []environment.Profile{profile}, now)
		if projectionErr != nil {
			logRequestError(r, "project profile preparation", projectionErr)
			writeAPIError(w, 503, "profiles_unavailable", "Environment preparation could not be observed")
			return
		}
		public := profiles[0].PublicAt(now)
		if _, call := mobileCaller(r); call == mobileCallVerified {
			// A device does not see archived profiles at all.
			if !mobileview.Visible(public) {
				writeAPIError(w, http.StatusNotFound, "profile_not_found", "Environment profile was not found")
				return
			}
			writeJSON(w, success, map[string]any{"profile": mobileview.FromProfile(public), "server_time": now})
			return
		}
		writeJSON(w, success, map[string]any{"profile": public, "server_time": now})
	}
}

func (api profileAPI) project(ctx context.Context, profiles []environment.Profile, now time.Time) ([]environment.Profile, error) {
	if reader, ok := api.store.(interface {
		ProjectEnvironmentProfiles(context.Context, []environment.Profile, tools.ServiceConfig, time.Time) ([]environment.Profile, error)
	}); ok {
		return reader.ProjectEnvironmentProfiles(ctx, profiles, api.catalogConfig, now)
	}
	return profiles, nil
}

// projectFor adds preparation state, then the viewer's own last service
// starts. The marks are display only: when they cannot be read, the profiles
// are returned without them.
func (api profileAPI) projectFor(r *http.Request, viewerID string, profiles []environment.Profile, now time.Time) ([]environment.Profile, error) {
	profiles, err := api.project(r.Context(), profiles, now)
	if err != nil {
		return nil, err
	}
	if marks, ok := api.store.(serviceStartMarks); ok {
		marked, markErr := marks.AttachServiceStarts(r.Context(), viewerID, profiles, now)
		if markErr == nil {
			return marked, nil
		}
		logRequestError(r, "read service start marks", markErr)
	}
	return profiles, nil
}

type serviceStartMarks interface {
	AttachServiceStarts(context.Context, string, []environment.Profile, time.Time) ([]environment.Profile, error)
}
