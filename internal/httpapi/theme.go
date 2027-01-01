package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

type ThemeSettingsStore interface {
	LoadTheme(context.Context, string) (installation.ThemeSettings, error)
	SaveTheme(context.Context, string, int64, installation.Theme, installation.SandboxNameStyle) (installation.ThemeSettings, error)
}

type themeAPI struct {
	store   ThemeSettingsStore
	auth    authAPI
	changed func(owner string)
	setting ownerSetting[installation.ThemeSettings]
}

func (api themeAPI) register(mux routes) {
	api.setting = ownerSetting[installation.ThemeSettings]{
		path:            "/v1/settings/theme",
		title:           "Theme settings",
		savedName:       "theme",
		unavailableCode: "theme_settings_unavailable",
		conflictMessage: "Theme changed in another session.",
		load:            api.store.LoadTheme,
		describe:        func(saved installation.ThemeSettings) string { return string(saved.Theme) },
		device:          func(saved installation.ThemeSettings) any { return mobileview.FromTheme(saved) },
		changed:         api.changed,
	}
	api.setting.register(mux, api.auth, api.update)
}

func (api themeAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision         *int64                         `json:"expected_revision"`
		Theme            *installation.Theme            `json:"theme"`
		SandboxNameStyle *installation.SandboxNameStyle `json:"sandbox_name_style"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.Theme == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more) and theme are required")
		return
	}
	if !input.Theme.Valid() {
		writeAPIError(w, http.StatusBadRequest, "invalid_theme", "Choose dark or light")
		return
	}
	var style installation.SandboxNameStyle
	if input.SandboxNameStyle != nil {
		style = *input.SandboxNameStyle
		if !style.Valid() {
			writeAPIError(w, http.StatusBadRequest, "invalid_sandbox_name_style", "Choose badge or text")
			return
		}
	}
	settings, err := api.store.SaveTheme(r.Context(), owner, *input.Revision, *input.Theme, style)
	api.setting.notify(owner, err)
	if errors.Is(err, installation.ErrThemeConflict) {
		api.setting.conflict(w, r, owner)
		return
	}
	api.setting.respond(w, r, settings, err)
}
