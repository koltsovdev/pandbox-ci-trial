package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type integrationAPI struct {
	service *integrations.Service
	auth    authAPI
}

type connectionChecker interface {
	RetryCodexConnection(ctx context.Context, ownerID string) error
	CheckClaudeConnection(ctx context.Context, ownerID string) error
}

// connectionCheckAPI starts a check of an agent's connection, from the
// browser or from a device.
type connectionCheckAPI struct {
	service connectionChecker
	auth    authAPI
}

func (api connectionCheckAPI) register(mux routes) {
	for path, check := range map[string]ownerHandler{"codex": api.codex, "claude": api.claude} {
		mux.HandleFunc("POST /api/v1/integrations/"+path+"/check", principalOrMobile(api.auth.requireOwner(check),
			func(w http.ResponseWriter, r *http.Request, principal auth.Principal) { check(w, r, principal.Owner) }))
	}
}

func (api connectionCheckAPI) codex(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	if err := api.service.RetryCodexConnection(r.Context(), owner.ID); err != nil {
		logRequestError(r, "retry Codex connection", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Codex connection check is unavailable")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (api connectionCheckAPI) claude(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	if err := api.service.CheckClaudeConnection(r.Context(), owner.ID); err != nil {
		logRequestError(r, "check Claude connection", err)
		writeAPIError(w, http.StatusConflict, "claude_check_not_ready", "Save the token and wait for delivery before checking the connection")
		return
	}
	if _, call := mobileCaller(r); call == mobileCallVerified {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true})
}

func (api integrationAPI) register(mux routes) {
	mux.HandleFunc("GET /api/v1/integrations", principalOrMobile(api.auth.requireOwner(api.status), api.mobileStatus))
	connectionCheckAPI{service: api.service, auth: api.auth}.register(mux)
	edit := func(next ownerHandler) http.HandlerFunc {
		return api.auth.ownerOrDevice(api.auth.requireOwner(next), next)
	}
	mux.HandleFunc("PUT /api/v1/integrations/claude/context", edit(api.setClaudeContext))
	mux.HandleFunc("PUT /api/v1/integrations/claude", edit(api.connectClaude))
	mux.HandleFunc("PUT /api/v1/integrations/gitlab", edit(api.connectGitLab))
	mux.HandleFunc("PUT /api/v1/integrations/github", edit(api.connectGitHub))
	mux.HandleFunc("DELETE /api/v1/integrations/{kind}", edit(api.disconnect))
	mux.HandleFunc("POST /api/v1/integrations/codex/login", api.auth.requireOwner(api.startCodexLogin))
	mux.HandleFunc("GET /api/v1/integrations/codex/login/current", api.auth.requireOwner(api.currentCodexLogin))
	mux.HandleFunc("GET /api/v1/integrations/codex/login/{id}", api.auth.requireOwner(api.codexLogin))
	mux.HandleFunc("DELETE /api/v1/integrations/codex/login/{id}", api.auth.requireOwner(api.cancelCodexLogin))
}

func (api integrationAPI) currentCodexLogin(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	flow, err := api.service.CurrentLoginFlow(owner.ID)
	if err != nil {
		if errors.Is(err, integrations.ErrLoginFlowNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		logRequestError(r, "read current Codex login", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Codex login status is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"login": flow})
}

func (api integrationAPI) status(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	status, err := api.service.Status(r.Context(), owner.ID)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Integration status is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": status})
}

// mobileStatus is a device's own view: see mobileview.Integrations. A sign-in
// that cannot be read is left out; the status names a broken record itself.
func (api integrationAPI) mobileStatus(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	owner := principal.Owner.ID
	status, err := api.service.Status(r.Context(), owner)
	if err != nil {
		logRequestError(r, "read integrations for a device", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Integration status is unavailable")
		return
	}
	var signIn *bool
	if running, err := api.service.SignInRunning(r.Context(), owner); err != nil {
		logRequestError(r, "read the Codex sign-in for a device", err)
	} else {
		signIn = &running
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": workspace.MobileIntegrations(status, signIn, time.Now())})
}

func (api integrationAPI) connectGitLab(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var input struct {
		Token string `json:"token"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	if err := api.service.ConnectGitLab(r.Context(), owner.ID, input.Token, api.auth.deviceMayWrite(r)); err != nil {
		if writeDeviceRefusal(w, err) {
			return
		}
		logRequestError(r, "connect GitLab", err)
		if !errors.Is(err, integrations.ErrTokenRefused) {
			writeUnconfirmedIntegration(w, "Could not confirm that the GitLab token was saved; read the connection again")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_gitlab_token", "GitLab could not verify this token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connected": true})
}

func (api integrationAPI) connectGitHub(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var input struct {
		Token string `json:"token"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	kind, err := api.service.ConnectGitHub(r.Context(), owner.ID, input.Token, api.auth.deviceMayWrite(r))
	if err != nil {
		if writeDeviceRefusal(w, err) {
			return
		}
		logRequestError(r, "connect GitHub", err)
		if !errors.Is(err, integrations.ErrTokenRefused) {
			writeUnconfirmedIntegration(w, "Could not confirm that the GitHub token was saved; read the connection again")
			return
		}
		message := "GitHub could not verify this token"
		switch {
		case errors.Is(err, github.ErrTokenScope):
			message = "This classic GitHub token needs the repo scope"
		case errors.Is(err, github.ErrTokenUnsupported):
			message = "Use a GitHub personal access token (classic or fine-grained)"
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_github_token", message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connected": true, "token_type": kind})
}

// writeUnconfirmedIntegration answers a failure of Pandbox itself. The store
// may have taken the change and lost the answer.
func writeUnconfirmedIntegration(w http.ResponseWriter, message string) {
	writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", message)
}

func (api integrationAPI) disconnect(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	if err := api.service.Disconnect(r.Context(), owner.ID, r.PathValue("kind"), api.auth.deviceMayWrite(r)); err != nil {
		if writeDeviceRefusal(w, err) {
			return
		}
		if !errors.Is(err, integrations.ErrUnknownIntegration) {
			logRequestError(r, "disconnect integration", err)
			writeUnconfirmedIntegration(w, "Could not confirm the disconnect; read the connection again")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Integration could not be disconnected")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api integrationAPI) startCodexLogin(w http.ResponseWriter, _ *http.Request, owner auth.Owner) {
	flow, err := api.service.StartCodexLogin(owner.ID, owner.SessionVersion)
	if err != nil {
		writeAPIError(w, http.StatusConflict, "login_in_progress", "A Codex login is already running")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"login": flow})
}

func (api integrationAPI) codexLogin(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	flow, err := api.service.LoginFlow(owner.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, integrations.ErrLoginFlowNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "Codex login was not found")
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Codex login state is temporarily unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"login": flow})
}

func (api integrationAPI) cancelCodexLogin(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	if err := api.service.CancelLogin(owner.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, integrations.ErrLoginFlowNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "Codex login was not found")
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Codex login could not be canceled yet")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (api integrationAPI) connectClaude(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var input struct {
		Token string `json:"token"`
	}
	if !api.auth.decodeChange(w, r, &input) {
		return
	}
	if err := api.service.ConnectClaude(r.Context(), owner.ID, input.Token, api.auth.deviceMayWrite(r)); err != nil {
		if writeDeviceRefusal(w, err) {
			return
		}
		if !errors.Is(err, integrations.ErrTokenRefused) {
			logRequestError(r, "connect Claude", err)
			writeUnconfirmedIntegration(w, "Could not confirm that the Claude token was saved; read the connection again")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_claude_token", fmt.Sprintf("Enter the subscription token as one line without spaces, up to %d characters", integrations.ClaudeTokenLimit))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"saved": true})
}

func (api integrationAPI) setClaudeContext(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var body struct {
		AutoCompact    *bool  `json:"auto_compact"`
		Threshold      int    `json:"threshold"`
		PercentageBase string `json:"percentage_base"`
	}
	if !api.auth.decodeChange(w, r, &body) {
		return
	}
	input := appRuntime.ClaudeContextSettings{Threshold: body.Threshold, PercentageBase: body.PercentageBase}
	if body.AutoCompact != nil {
		input.AutoCompact = *body.AutoCompact
	}
	if body.AutoCompact == nil || !input.Valid() {
		writeAPIError(w, http.StatusBadRequest, "invalid_claude_context", invalidClaudeContextMessage)
		return
	}
	if err := api.service.SetClaudeContextSettings(r.Context(), owner.ID, input, api.auth.deviceMayWrite(r)); err != nil {
		if writeDeviceRefusal(w, err) {
			return
		}
		logRequestError(r, "save Claude context settings", err)
		writeClaudeContextFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var invalidClaudeContextMessage = fmt.Sprintf("Threshold must be %d–%d and percentage_base must be %s or %s",
	appRuntime.ClaudeThresholdMin, appRuntime.ClaudeThresholdMax, appRuntime.ClaudePercentOfThreshold, appRuntime.ClaudePercentOfWindow)

// Saved settings whose delivery failed are not lost: the coordinator retries.
func writeClaudeContextFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, integrations.ErrClaudeContextDeliveryPending) {
		writeAPIError(w, http.StatusServiceUnavailable, "delivery_pending", "Claude context settings were saved; delivery retries automatically")
		return
	}
	writeUnconfirmedIntegration(w, "Could not confirm that the Claude context settings were saved; read them again")
}
