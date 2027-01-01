package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
)

type ReleaseUpdates interface {
	Settings(context.Context, string) (publicrelease.Settings, error)
	SetEnabled(context.Context, string, int64, bool) (publicrelease.Settings, error)
}

func registerReleaseUpdates(mux routes, auth authAPI, updates ReleaseUpdates, changed func(owner string)) {
	setting := ownerSetting[publicrelease.Settings]{
		path: "/v1/settings/updates", title: "Release update settings",
		load: updates.Settings, unavailableCode: "release_updates_unavailable",
		device:  func(saved publicrelease.Settings) any { return mobileview.FromReleaseUpdates(saved) },
		changed: changed,
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input struct {
			Revision *int64 `json:"expected_revision"`
			Enabled  *bool  `json:"enabled"`
		}
		if !auth.decodeChange(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.Enabled == nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_release_update_settings", "Provide the update check preference and its expected revision.")
			return
		}
		saved, err := updates.SetEnabled(r.Context(), owner, *input.Revision, *input.Enabled)
		setting.notify(owner, err)
		switch {
		case errors.Is(err, installation.ErrReleaseUpdatePreferenceConflict):
			writeAPIError(w, http.StatusConflict, "revision_conflict", "Release update settings changed in another session.")
		case errors.Is(err, publicrelease.ErrUnsupported):
			writeAPIError(w, http.StatusConflict, "release_identity_unavailable", "Release update settings require a stable public installation.")
		default:
			setting.respond(w, r, saved, err)
		}
	})
}
