package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

type mattermostAPI struct {
	service *mattermost.Service
	auth    authAPI
}

func (api mattermostAPI) register(mux routes) {
	const base = "/api/v1/integrations/mattermost"
	mux.HandleFunc("GET "+base, principalOrMobile(api.auth.requireBrowserPrincipal(api.get), api.getForDevice))
	mux.HandleFunc("PUT "+base, principalOrMobile(api.auth.ownerBrowserMutation(api.configure), api.configureForDevice))
	mux.HandleFunc("PATCH "+base+"/presentation", api.auth.ownerBrowserMutationOrMobile(api.setPresentation))
	mux.HandleFunc("DELETE "+base, api.auth.ownerBrowserMutationOrMobile(api.disconnect))
	mux.HandleFunc("POST "+base+"/binding-code", api.auth.ownerBrowserMutation(api.issueCode))
	mux.HandleFunc("POST "+base+"/action", api.action)
}

func (api mattermostAPI) get(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	settings, err := api.service.Settings(r.Context(), principal.Owner.ID)
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, settings)
}

func (api mattermostAPI) configure(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input mattermost.SettingsInput
	if !decodeJSONLimit(w, r, &input, 16<<10) {
		return
	}
	settings, err := api.service.Configure(r.Context(), principal.Owner.ID, input)
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, settings)
}

func (api mattermostAPI) setPresentation(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var patch installation.ChatPresentationPatch
	if !decodeJSONLimit(w, r, &patch, 2<<10) {
		return
	}
	journalValue(w, patch)
	prefs, err := api.service.SetPresentation(r.Context(), principal.Owner.ID, patch, api.auth.deviceMayWrite(r))
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, presentationFor(principal, installation.ChatMattermost, prefs))
}

func (api mattermostAPI) issueCode(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	code, err := api.service.IssueCode(r.Context(), principal.Owner.ID)
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, code)
}

func (api mattermostAPI) disconnect(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if err := api.service.Disconnect(r.Context(), principal.Owner.ID, api.auth.deviceMayWrite(r)); err != nil {
		writeMattermostError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (api mattermostAPI) action(w http.ResponseWriter, r *http.Request) {
	var input mattermost.ActionRequest
	// Stock callbacks include trigger, team and display metadata. Only
	// the bound identity and signed action context are used.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "Invalid Mattermost action")
		return
	}
	response, err := api.service.Action(input)
	if err != nil {
		writeMattermostError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// presentationFor leaves out of a device's answer what the chat does not have.
func presentationFor(principal auth.Principal, provider installation.ChatProvider, prefs installation.ChatPresentation) any {
	if principal.Device == nil {
		return prefs
	}
	return mobileview.FromChatPresentation(provider, prefs)
}

func writeMattermostError(w http.ResponseWriter, r *http.Request, err error) {
	if writeDeviceRefusal(w, err) {
		return
	}
	switch {
	case errors.Is(err, installation.ErrInvalidChatPresentation):
		writeAPIError(w, http.StatusBadRequest, "invalid_mattermost_presentation", "Choose a valid Mattermost presentation setting.")
	case errors.Is(err, chatintegrations.ErrBindingAttemptsExhausted):
		writeAPIError(w, http.StatusTooManyRequests, "binding_attempts_exhausted", "Too many incorrect codes. Wait a few minutes and try again.")
	case errors.Is(err, mattermost.ErrInvalidSettings):
		writeAPIError(w, http.StatusBadRequest, "invalid_mattermost_settings", "Enter a Mattermost server URL, a bot token and a public Pandbox URL.")
	case errors.Is(err, mattermost.ErrInvalidSavedSettings):
		writeAPIError(w, http.StatusBadRequest, "invalid_saved_mattermost_settings", "The saved Mattermost configuration is invalid.")
	case errors.Is(err, mattermost.ErrBotVerification):
		writeAPIError(w, http.StatusBadRequest, "mattermost_verification_failed", "Could not verify the Mattermost bot account or the post size limit.")
	case errors.Is(err, mattermost.ErrAlreadyBound):
		writeAPIError(w, http.StatusConflict, "mattermost_binding_unavailable", "A Mattermost owner is already bound to this bot.")
	case errors.Is(err, mattermost.ErrNotConfigured):
		writeAPIError(w, http.StatusConflict, "mattermost_binding_unavailable", "Save the Mattermost configuration first.")
	case errors.Is(err, mattermost.ErrActionForbidden):
		writeAPIError(w, http.StatusForbidden, "mattermost_action_refused", "Mattermost action is not authorized")
	case errors.Is(err, mattermost.ErrActionInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_mattermost_action", "Mattermost action is incomplete")
	default:
		logRequestError(r, "Mattermost settings", err)
		writeAPIError(w, http.StatusServiceUnavailable, "mattermost_unavailable", "Pandbox could not complete the Mattermost request")
	}
}
