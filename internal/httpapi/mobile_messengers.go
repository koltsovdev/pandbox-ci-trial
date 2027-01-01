package httpapi

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

// A device reads the two bots, changes how they write, and disconnects one.
// Their tokens and addresses and the linked owner are the browser's.

func (api mattermostAPI) getForDevice(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	settings, err := api.service.Settings(r.Context(), principal.Owner.ID)
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, mobileview.FromMattermost(settings))
}

func (api mattermostAPI) configureForDevice(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		ServerURL         json.RawMessage               `json:"server_url"`
		PublicURL         json.RawMessage               `json:"public_url"`
		BotToken          json.RawMessage               `json:"bot_token"`
		ChannelHeaderMode credentials.ChannelHeaderMode `json:"channel_header_mode"`
	}
	if !decodeJSONLimit(w, r, &input, 2<<10) || refuseBotConnection(w, input.ServerURL, input.PublicURL, input.BotToken) {
		return
	}
	journalValue(w, map[string]any{"channel_header_mode": input.ChannelHeaderMode})
	settings, err := api.service.SetChannelHeaderMode(r.Context(), principal.Owner.ID, input.ChannelHeaderMode, api.auth.deviceMayWrite(r))
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, mobileview.FromMattermost(settings))
}

func (api telegramAPI) getForDevice(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	settings, err := api.service.Settings(r.Context(), principal.Owner.ID)
	writeTelegramResponse(w, r, mobileview.FromTelegram(settings), err)
}

func (api telegramAPI) configureForDevice(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		BotToken       json.RawMessage               `json:"bot_token"`
		StatusCardMode credentials.ChannelHeaderMode `json:"status_card_mode"`
	}
	if !decodeJSONLimit(w, r, &input, 2<<10) || refuseBotConnection(w, input.BotToken) {
		return
	}
	journalValue(w, map[string]any{"status_card_mode": input.StatusCardMode})
	started := time.Now()
	settings, err := api.service.SetStatusCardMode(r.Context(), principal.Owner.ID, input.StatusCardMode, api.auth.deviceMayWrite(r))
	logTelegramConfigureFailure(r, err, time.Since(started))
	writeTelegramResponse(w, r, mobileview.FromTelegram(settings), err)
}

// refuseBotConnection: null is a field that was not sent.
func refuseBotConnection(w http.ResponseWriter, fields ...json.RawMessage) bool {
	for _, field := range fields {
		if field != nil && string(field) != "null" {
			writeAPIError(w, http.StatusForbidden, "mobile_option_forbidden", "The bot is connected in the browser")
			return true
		}
	}
	return false
}
