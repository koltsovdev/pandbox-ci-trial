package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type OwnerViewSettingsStore interface {
	LoadOwnerView(context.Context, string) (installation.OwnerViewSettings, error)
	SaveOwnerView(context.Context, string, int64, installation.OwnerView) (installation.OwnerViewSettings, error)
}

func registerOwnerView(mux routes, api authAPI, store OwnerViewSettingsStore, streams *workspace.Manager) {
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
	put := func(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
		var input struct {
			Revision *int64          `json:"expected_revision"`
			View     *ownerViewInput `json:"view"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		invalid := func() {
			writeAPIError(w, http.StatusBadRequest, "invalid_view", "Provide a valid view and its expected revision.")
		}
		if input.Revision == nil || *input.Revision < 0 || input.View == nil || input.View.GroupByRepository == nil ||
			(principal.Device == nil && input.View.HiddenFeedSources == nil) {
			invalid()
			return
		}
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
		view, ok := input.View.resolve(current.View)
		if !ok {
			invalid()
			return
		}
		if principal.Device != nil {
			if refusal := api.recheckDevice(r, principal); refusal != nil {
				refusal.write(w)
				return
			}
		}
		// The store checks the revision again in the write itself.
		saved, err := store.SaveOwnerView(r.Context(), owner, *input.Revision, view)
		if errors.Is(err, installation.ErrOwnerViewConflict) {
			respondConflict(w)
			return
		}
		if err == nil && streams != nil {
			streams.NotifyOwnerView(owner, saved.Revision)
		}
		respond(w, r, saved, err)
	}
	browser := api.mutation(api.authorizeOwnerPrincipal(setting.title, put))
	mux.HandleFunc("PUT "+setting.path, principalOrMobile(browser, put))
}

type ownerViewInput struct {
	HiddenFeedSources json.RawMessage `json:"hidden_feed_sources"`
	GroupByRepository *bool           `json:"group_by_repository"`
	SessionSort       string          `json:"session_sort"`
	SessionShow       string          `json:"session_show"`
	SessionGroup      json.RawMessage `json:"session_group"`
	SessionOrder      json.RawMessage `json:"session_order"`
	ShowAutomatic     json.RawMessage `json:"show_automatic"`
	CollapsedSections json.RawMessage `json:"collapsed_sections"`
}

// Omission keeps the saved value. Null is not a request to reset a field.
func readViewField[T any](raw json.RawMessage, saved T, dest *T) bool {
	if raw == nil {
		*dest = saved
		return true
	}
	return string(raw) != "null" && json.Unmarshal(raw, dest) == nil
}

func (in ownerViewInput) resolve(saved *installation.OwnerView) (installation.OwnerView, bool) {
	previous := installation.OwnerView{HiddenFeedSources: []string{}, GroupByRepository: true}
	if saved != nil {
		previous = *saved
	}
	previous = previous.WithDefaults()
	view := installation.OwnerView{
		GroupByRepository: *in.GroupByRepository, SessionSort: cmp.Or(in.SessionSort, "activity"), SessionShow: in.SessionShow,
	}
	if !readViewField(in.HiddenFeedSources, previous.HiddenFeedSources, &view.HiddenFeedSources) ||
		!readViewField(in.SessionGroup, previous.SessionGroup, &view.SessionGroup) ||
		!readViewField(in.SessionOrder, previous.SessionOrder, &view.SessionOrder) ||
		!readViewField(in.ShowAutomatic, previous.ShowAutomatic, &view.ShowAutomatic) ||
		!readViewField(in.CollapsedSections, previous.CollapsedSections, &view.CollapsedSections) || !view.Valid() {
		return installation.OwnerView{}, false
	}
	view.Reconcile(previous)
	return view, true
}
