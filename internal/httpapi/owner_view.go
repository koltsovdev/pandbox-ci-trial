package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
)

type OwnerViewSettingsStore interface {
	LoadOwnerView(context.Context, string) (installation.OwnerViewSettings, error)
	SaveOwnerView(context.Context, string, int64, installation.OwnerView) (installation.OwnerViewSettings, error)
}

func registerOwnerView(mux *http.ServeMux, auth authAPI, store OwnerViewSettingsStore) {
	setting := ownerSetting[installation.OwnerViewSettings]{
		path: "/v1/settings/view", title: "View settings", load: store.LoadOwnerView,
		unavailableCode: "view_settings_unavailable",
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input struct {
			Revision *int64 `json:"expected_revision"`
			View     *struct {
				installation.OwnerView
				GroupByRepository *bool `json:"group_by_repository"`
			} `json:"view"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.View == nil || input.View.GroupByRepository == nil || !input.View.Valid() {
			writeAPIError(w, http.StatusBadRequest, "invalid_view", "Provide a valid view and its expected revision.")
			return
		}
		view := input.View.OwnerView
		view.GroupByRepository = *input.View.GroupByRepository
		saved, err := store.SaveOwnerView(r.Context(), owner, *input.Revision, view)
		if errors.Is(err, installation.ErrOwnerViewConflict) {
			writeAPIError(w, http.StatusConflict, "revision_conflict", "View settings changed in another session.")
			return
		}
		setting.respond(w, r, saved, err)
	}, setting.respond)
}
