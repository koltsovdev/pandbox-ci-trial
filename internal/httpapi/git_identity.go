package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

type GitIdentitySettingsStore interface {
	LoadGitIdentity(context.Context, string) (installation.GitIdentitySettings, error)
	SaveGitIdentity(context.Context, string, int64, string, string) (installation.GitIdentitySettings, error)
}

type gitIdentityAPI struct {
	store   GitIdentitySettingsStore
	auth    authAPI
	changed func(owner string)
	setting ownerSetting[installation.GitIdentitySettings]
}

// gitIdentityView is the saved identity, empty for the default, with the
// default the form shows while nothing is saved.
type gitIdentityView struct {
	Name     string                   `json:"name"`
	Email    string                   `json:"email"`
	Revision int64                    `json:"revision"`
	Default  installation.GitIdentity `json:"default"`
}

func (api gitIdentityAPI) register(mux routes) {
	api.setting = ownerSetting[installation.GitIdentitySettings]{
		path:            "/v1/settings/git-identity",
		title:           "Git identity settings",
		savedName:       "Git identity",
		unavailableCode: "git_identity_settings_unavailable",
		conflictMessage: "Git identity changed in another session.",
		load:            api.store.LoadGitIdentity,
		describe: func(saved installation.GitIdentitySettings) string {
			if saved.Name == "" && saved.Email == "" {
				return "the default, " + saved.Effective().String()
			}
			return saved.Effective().String()
		},
		view: func(saved installation.GitIdentitySettings) any {
			return gitIdentityView{Name: saved.Name, Email: saved.Email, Revision: saved.Revision, Default: installation.DefaultGitIdentity()}
		},
		device:  func(saved installation.GitIdentitySettings) any { return mobileview.FromGitIdentity(saved) },
		changed: api.changed,
	}
	api.setting.register(mux, api.auth, api.update)
}

func (api gitIdentityAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision *int64  `json:"expected_revision"`
		Name     *string `json:"name"`
		Email    *string `json:"email"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.Name == nil || input.Email == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more), name and email are required")
		return
	}
	settings, err := api.store.SaveGitIdentity(r.Context(), owner, *input.Revision, *input.Name, *input.Email)
	api.setting.notify(owner, err)
	var invalid *installation.InvalidGitIdentityError
	switch {
	case errors.Is(err, installation.ErrGitIdentityConflict):
		api.setting.conflict(w, r, owner)
	case errors.As(err, &invalid):
		writeAPIError(w, http.StatusBadRequest, "invalid_git_identity", invalid.Reason)
	default:
		api.setting.respond(w, r, settings, err)
	}
}
