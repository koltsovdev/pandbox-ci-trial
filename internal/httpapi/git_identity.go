package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
)

type GitIdentitySettingsStore interface {
	LoadGitIdentity(context.Context, string) (installation.GitIdentitySettings, error)
	SaveGitIdentity(context.Context, string, int64, string, string) (installation.GitIdentitySettings, error)
}

type gitIdentityAPI struct {
	store   GitIdentitySettingsStore
	auth    authAPI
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

func (api gitIdentityAPI) register(mux *http.ServeMux) {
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
	}
	api.setting.register(mux, api.auth, api.update, api.respond)
}

func (api gitIdentityAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision *int64  `json:"expected_revision"`
		Name     *string `json:"name"`
		Email    *string `json:"email"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.Name == nil || input.Email == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more), name and email are required")
		return
	}
	settings, err := api.store.SaveGitIdentity(r.Context(), owner, *input.Revision, *input.Name, *input.Email)
	if errors.Is(err, installation.ErrGitIdentityConflict) {
		api.setting.conflict(w, r, owner)
		return
	}
	api.respond(w, r, settings, err)
}

func (api gitIdentityAPI) respond(w http.ResponseWriter, r *http.Request, settings installation.GitIdentitySettings, err error) {
	var invalid *installation.InvalidGitIdentityError
	if errors.As(err, &invalid) {
		writeAPIError(w, http.StatusBadRequest, "invalid_git_identity", invalid.Reason)
		return
	}
	if err != nil {
		api.setting.respond(w, r, settings, err)
		return
	}
	writeJSON(w, http.StatusOK, gitIdentityView{Name: settings.Name, Email: settings.Email, Revision: settings.Revision, Default: installation.DefaultGitIdentity()})
}
