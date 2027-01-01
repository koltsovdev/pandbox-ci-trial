package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
)

type SandboxNamesStore interface {
	LoadSandboxNames(context.Context, string) (session.NameSetting, error)
	SaveSandboxNames(context.Context, string, int64, string) (session.NameSetting, error)
}

func registerSandboxNames(mux routes, auth authAPI, store SandboxNamesStore, changed func(owner string)) {
	setting := ownerSetting[session.NameSetting]{
		path: "/v1/settings/sandbox-names", title: "Sandbox name settings", savedName: "set",
		unavailableCode: "sandbox_names_unavailable", conflictMessage: "The sandbox names changed in another session.",
		load:     store.LoadSandboxNames,
		describe: func(saved session.NameSetting) string { return saved.Set },
		view: func(saved session.NameSetting) any {
			return struct {
				session.NameSetting
				Sets []session.NameSet `json:"sets"`
			}{saved, session.NameSets()}
		},
		device:  func(saved session.NameSetting) any { return mobileview.FromSandboxNames(saved, session.NameSets()) },
		changed: changed,
	}
	setting.register(mux, auth, func(w http.ResponseWriter, r *http.Request, owner string) {
		var input struct {
			Revision *int64  `json:"expected_revision"`
			Set      *string `json:"set"`
		}
		if !auth.decodeChange(w, r, &input) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || input.Set == nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more) and set are required")
			return
		}
		saved, err := store.SaveSandboxNames(r.Context(), owner, *input.Revision, *input.Set)
		setting.notify(owner, err)
		switch {
		case errors.Is(err, session.ErrUnknownNameSet):
			writeAPIError(w, http.StatusBadRequest, "unknown_name_set", "Choose one of the listed name sets")
		case errors.Is(err, session.ErrNameSettingConflict):
			setting.conflict(w, r, owner)
		default:
			setting.respond(w, r, saved, err)
		}
	})
}
