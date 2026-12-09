package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
)

type ReleaseUpdates interface {
	Settings(context.Context, string) (publicrelease.Settings, error)
	SetEnabled(context.Context, string, int64, bool) (publicrelease.Settings, error)
}

func registerReleaseUpdates(mux *http.ServeMux, auth authAPI, updates ReleaseUpdates) {
	setting := ownerSetting[publicrelease.Settings]{
		path: "/v1/settings/updates", title: "Release update settings",
		load: updates.Settings, unavailableCode: "release_updates_unavailable",
	}
	respond := func(w http.ResponseWriter, r *http.Request, value publicrelease.Settings, err error) {
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case errors.Is(err, installation.ErrReleaseUpdatePreferenceConflict):
			writeAPIError(w, http.StatusConflict, "revision_conflict", "Release update settings changed in another session.")
		case errors.Is(err, publicrelease.ErrUnsupported):
			writeAPIError(w, http.StatusConflict, "release_identity_unavailable", "Release update settings require a stable public installation.")
		default:
			setting.respond(w, r, value, err)
		}
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input struct {
			Revision *int64 `json:"expected_revision"`
			Enabled  *bool  `json:"enabled"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.Enabled == nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_release_update_settings", "Provide the update check preference and its expected revision.")
			return
		}
		saved, err := updates.SetEnabled(r.Context(), owner, *input.Revision, *input.Enabled)
		respond(w, r, saved, err)
	}, respond)
}
