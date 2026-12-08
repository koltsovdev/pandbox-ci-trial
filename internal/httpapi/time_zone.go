package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/installation"
)

type TimeZoneSettingsStore interface {
	LoadTimeZone(context.Context, string) (installation.TimeZoneSettings, error)
	SaveTimeZone(context.Context, string, int64, string) (installation.TimeZoneSettings, error)
}

type timeZoneAPI struct {
	store   TimeZoneSettingsStore
	auth    authAPI
	setting ownerSetting[installation.TimeZoneSettings]
}

func (api timeZoneAPI) register(mux *http.ServeMux) {
	api.setting = ownerSetting[installation.TimeZoneSettings]{
		path:            "/v1/settings/time-zone",
		title:           "Time zone settings",
		savedName:       "time zone",
		unavailableCode: "time_zone_settings_unavailable",
		conflictMessage: "Time zone changed in another session.",
		load:            api.store.LoadTimeZone,
		describe:        func(saved installation.TimeZoneSettings) string { return saved.TimeZone },
	}
	api.setting.register(mux, api.auth, api.update, api.respond)
}

func (api timeZoneAPI) update(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Revision *int64  `json:"expected_revision"`
		TimeZone *string `json:"time_zone"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || input.TimeZone == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "expected_revision (0 or more) and time_zone are required")
		return
	}
	settings, err := api.store.SaveTimeZone(r.Context(), owner, *input.Revision, *input.TimeZone)
	if errors.Is(err, installation.ErrTimeZoneConflict) {
		api.setting.conflict(w, r, owner)
		return
	}
	api.respond(w, r, settings, err)
}

func (api timeZoneAPI) respond(w http.ResponseWriter, r *http.Request, settings installation.TimeZoneSettings, err error) {
	if errors.Is(err, installation.ErrInvalidTimeZone) {
		writeAPIError(w, http.StatusBadRequest, "invalid_time_zone", "Choose an IANA time zone such as Europe/Berlin or UTC")
		return
	}
	api.setting.respond(w, r, settings, err)
}
