package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

type OwnerViewSettingsStore interface {
	LoadOwnerView(context.Context, string) (installation.OwnerViewSettings, error)
	SaveOwnerView(context.Context, string, int64, installation.OwnerView) (installation.OwnerViewSettings, error)
}

func registerOwnerView(mux routes, api authAPI, store OwnerViewSettingsStore) {
	setting := ownerSetting[installation.OwnerViewSettings]{
		path: "/v1/settings/view", title: "View settings", load: store.LoadOwnerView,
		unavailableCode: "view_settings_unavailable",
	}
	respond := func(w http.ResponseWriter, r *http.Request, value installation.OwnerViewSettings, err error) {
		if _, call := mobileCaller(r); call == mobileCallVerified && err == nil {
			writeJSON(w, http.StatusOK, mobileview.ProjectOwnerView(value))
			return
		}
		setting.respond(w, r, value, err)
	}
	mux.HandleFunc("GET "+setting.path, api.authorizeOwnerBrowserOrMobile(setting.title, func(w http.ResponseWriter, r *http.Request, owner string) {
		value, err := setting.load(r.Context(), owner)
		respond(w, r, value, err)
	}))
	respondConflict := func(w http.ResponseWriter) {
		writeAPIError(w, http.StatusConflict, "revision_conflict", "View settings changed in another session.")
	}
	save := func(w http.ResponseWriter, r *http.Request, owner string, revision int64, view installation.OwnerView) {
		saved, err := store.SaveOwnerView(r.Context(), owner, revision, view)
		if errors.Is(err, installation.ErrOwnerViewConflict) {
			respondConflict(w)
			return
		}
		respond(w, r, saved, err)
	}
	invalidView := func(w http.ResponseWriter) {
		writeAPIError(w, http.StatusBadRequest, "invalid_view", "Provide a valid view and its expected revision.")
	}
	browser := api.mutation(api.authorizeOwnerBrowser(setting.title, func(w http.ResponseWriter, r *http.Request, owner string) {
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
			invalidView(w)
			return
		}
		view := input.View.OwnerView
		view.GroupByRepository = *input.View.GroupByRepository
		save(w, r, owner, *input.Revision, view)
	}))
	mux.HandleFunc("PUT "+setting.path, principalOrMobile(browser, func(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
		var input struct {
			Revision *int64 `json:"expected_revision"`
			View     *struct {
				GroupByRepository *bool  `json:"group_by_repository"`
				SessionSort       string `json:"session_sort"`
				SessionShow       string `json:"session_show"`
			} `json:"view"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.View == nil || input.View.GroupByRepository == nil {
			invalidView(w)
			return
		}
		view := installation.OwnerView{HiddenFeedSources: []string{}, GroupByRepository: *input.View.GroupByRepository,
			SessionSort: input.View.SessionSort, SessionShow: input.View.SessionShow}
		if !view.Valid() {
			invalidView(w)
			return
		}
		// Copy browser filters only from the revision the device is editing.
		// SaveOwnerView checks that revision again against concurrent writes.
		owner := principal.Owner.ID
		current, err := setting.load(r.Context(), owner)
		if err != nil {
			respond(w, r, current, err)
			return
		}
		if current.Revision != *input.Revision {
			respondConflict(w)
			return
		}
		if current.View != nil {
			view.HiddenFeedSources = current.View.HiddenFeedSources
		}
		if refusal := api.recheckDevice(r, principal); refusal != nil {
			refusal.write(w)
			return
		}
		save(w, r, owner, *input.Revision, view)
	}))
}
