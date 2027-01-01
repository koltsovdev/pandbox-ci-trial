package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

// mobileAPI serves the mobile app's own routes and the browser's device
// management. Its authenticated routes receive the principal from
// mobileGate.
type mobileAPI struct {
	auth      authAPI
	available bool
}

func (api mobileAPI) register(mux routes) {
	mux.HandleFunc("GET "+mobileConfigPath, api.config)
	mux.HandleFunc("POST "+mobileLoginPath, api.signIn(api.login))
	mux.HandleFunc("POST "+mobileLoginStartPath, api.signIn(api.startLogin))
	mux.HandleFunc("POST "+mobileLoginCompletePath, api.signIn(api.completeLogin))
	mux.HandleFunc("POST "+mobileLogoutPath, api.logout)
	mux.HandleFunc("GET "+mobileSessionPath, api.session)
	a := api.auth
	mux.HandleFunc("GET "+mobileDevicesPath, a.requireBrowserPrincipal(api.listDevices))
	mux.HandleFunc("DELETE "+mobileDevicesPath, a.mutation(a.requireBrowserPrincipal(api.revokeAllDevices)))
	mux.HandleFunc("DELETE "+mobileDevicesPath+"/{id}", a.mutation(a.requireBrowserPrincipal(api.revokeDevice)))
}

// mobileDeviceView is the only form of a device the API returns.
type mobileDeviceView struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	Platform   auth.MobilePlatform `json:"platform"`
	CreatedAt  time.Time           `json:"created_at"`
	ExpiresAt  time.Time           `json:"expires_at"`
	LastUsedAt *time.Time          `json:"last_used_at,omitempty"`
}

func viewMobileDevice(device auth.MobileDevice) mobileDeviceView {
	return mobileDeviceView{ID: device.ID, Name: device.Name, Platform: device.Platform, CreatedAt: device.CreatedAt, ExpiresAt: device.ExpiresAt, LastUsedAt: device.LastUsedAt}
}

// mobileAccessState never gets "resource_settings": an app already installed
// reads it as leave to lower the limits without asking the user to confirm.
type mobileAccessState struct {
	AccountSettings        bool   `json:"account_settings"`
	AgentConnections       bool   `json:"agent_connections"`
	APIConnectionEdit      bool   `json:"api_connection_edit"`
	CheckedDeletion        bool   `json:"checked_deletion"`
	ComponentRefresh       bool   `json:"component_refresh"`
	EnvironmentConnections bool   `json:"environment_connections"`
	EnvironmentCreate      bool   `json:"environment_create"`
	EnvironmentDelete      bool   `json:"environment_delete"`
	EnvironmentEdit        bool   `json:"environment_edit"`
	FeedAroundSeq          bool   `json:"feed_around_seq"`
	IntegrationEdit        bool   `json:"integration_edit"`
	IntegrationIcons       bool   `json:"integration_icons"`
	IntegrationStatus      bool   `json:"integration_status"`
	MergeUndo              bool   `json:"merge_undo"`
	MessengerOptions       bool   `json:"messenger_options"`
	MessengerSettings      bool   `json:"messenger_settings"`
	PreparationQueue       bool   `json:"preparation_queue"`
	QuestionUndo           bool   `json:"question_undo"`
	ResourceLimits         bool   `json:"resource_limits"`
	ResourceUsage          bool   `json:"resource_usage"`
	SandboxCount           bool   `json:"sandbox_count"`
	SandboxDetails         bool   `json:"sandbox_details"`
	ServiceTokenRevoke     bool   `json:"service_token_revoke"`
	TwoFactorStatus        bool   `json:"two_factor_status"`
	TwoStepLogin           bool   `json:"two_step_login"`
	Unread                 bool   `json:"unread"`
	Available              bool   `json:"available"`
	UnavailableReason      string `json:"unavailable_reason,omitempty"`
}

// config is public and reads no credential. It says which product and API
// versions answer and whether mobile access works here; nothing about the
// owner or their second factor.
func (api mobileAPI) config(w http.ResponseWriter, _ *http.Request) {
	state := mobileAccessState{AccountSettings: true, AgentConnections: true, APIConnectionEdit: true, CheckedDeletion: true, Available: api.available,
		ComponentRefresh: true, EnvironmentConnections: true, EnvironmentCreate: true, EnvironmentDelete: true, EnvironmentEdit: true, FeedAroundSeq: true,
		IntegrationEdit: true, IntegrationIcons: true, IntegrationStatus: true, MergeUndo: true, MessengerOptions: true, MessengerSettings: true, PreparationQueue: true, QuestionUndo: true, ResourceLimits: true, ResourceUsage: true, SandboxCount: true,
		SandboxDetails: true, ServiceTokenRevoke: true, TwoFactorStatus: true, TwoStepLogin: true, Unread: true}
	if !api.available {
		state.UnavailableReason = mobileUnavailableReason
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"product": "pandbox", "supported_mobile_api_versions": supportedMobileAPIVersions, "mobile_access": state})
}

func (api mobileAPI) signIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(r.Header.Values("Authorization")) != 0 || hasAuthCookie(r) {
			writeAPIError(w, http.StatusBadRequest, "ambiguous_credentials", "Sign-in takes no credentials besides its body")
			return
		}
		if !api.available {
			writeAPIError(w, http.StatusForbidden, "mobile_unavailable", "Mobile access requires an HTTPS public origin")
			return
		}
		next(w, r)
	}
}

func (api mobileAPI) startLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username       string              `json:"username"`
		Password       string              `json:"password"`
		DeviceName     string              `json:"device_name"`
		DevicePlatform auth.MobilePlatform `json:"device_platform"`
		Model          string              `json:"model"`
		OSVersion      string              `json:"os_version"`
		AppVersion     string              `json:"app_version"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	input := auth.MobileLoginInput{Username: in.Username, Password: in.Password, DeviceName: in.DeviceName, Platform: in.DevicePlatform,
		Model: in.Model, OSVersion: in.OSVersion, AppVersion: in.AppVersion}
	if err := input.ValidateStart(); err != nil {
		writeMobileLoginError(w, r, err)
		return
	}
	if !api.auth.allowAttempt(w, r, input.Username, "login") {
		return
	}
	grant, expires, err := api.auth.service.StartMobileLogin(r.Context(), input)
	if err != nil {
		writeMobileLoginError(w, r, err)
		return
	}
	api.auth.limiter.Success(r, input.Username, "login")
	writeJSON(w, http.StatusOK, map[string]any{"grant": grant, "expires_at": expires, "next_action": "verify_mfa"})
}

func (api mobileAPI) completeLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Grant        string `json:"grant"`
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	result, err := api.auth.service.CompleteMobileLogin(r.Context(), in.Grant, in.Code, in.RecoveryCode)
	if err != nil {
		writeMobileLoginError(w, r, err)
		return
	}
	writeMobileLoginResult(w, result)
}

func (api mobileAPI) login(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Username       string `json:"username"`
		Password       string `json:"password"`
		Code           string `json:"code"`
		RecoveryCode   string `json:"recovery_code"`
		DeviceName     string `json:"device_name"`
		DevicePlatform string `json:"device_platform"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	login := auth.MobileLoginInput{Username: input.Username, Password: input.Password, Code: input.Code,
		RecoveryCode: input.RecoveryCode, DeviceName: input.DeviceName, Platform: auth.MobilePlatform(input.DevicePlatform)}
	// The shape is checked before an attempt is spent: the budget is shared
	// with the browser sign-in, and a malformed request reads no credential.
	if err := login.Validate(); err != nil {
		writeMobileLoginError(w, r, err)
		return
	}
	if !api.auth.allowAttempt(w, r, input.Username, "login") {
		return
	}
	result, err := api.auth.service.MobileLogin(r.Context(), login)
	if err != nil {
		writeMobileLoginError(w, r, err)
		return
	}
	api.auth.limiter.Success(r, input.Username, "login")
	writeMobileLoginResult(w, result)
}

func writeMobileLoginResult(w http.ResponseWriter, result auth.MobileLoginResult) {
	writeJSON(w, http.StatusOK, map[string]any{"token": result.Token, "token_type": "Bearer", "expires_at": result.Device.ExpiresAt, "device": viewMobileDevice(result.Device)})
}

func writeMobileLoginError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Sign-in request is invalid")
	case errors.Is(err, auth.ErrLoginChallengeExpired):
		writeAPIError(w, http.StatusUnauthorized, "login_challenge_expired", "Start sign-in again")
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeAPIError(w, http.StatusUnauthorized, "invalid_credentials", "Username, password or code is not correct")
	case errors.Is(err, auth.ErrTwoFactorNotEnabled):
		writeAPIError(w, http.StatusForbidden, "two_factor_not_enabled", "Turn on two-factor authentication in the web app first")
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "300")
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "Too many authentication attempts")
	case errors.Is(err, auth.ErrConflict):
		writeAPIError(w, http.StatusConflict, "auth_conflict", "Authentication state changed; sign in again")
	default:
		logRequestError(r, "mobile sign-in", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Authentication service is unavailable")
	}
}

// requireMobile hands the gate's principal to next. Without one the route
// was reached without a mobile credential.
func requireMobile(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, ok := mobilePrincipalFrom(r.Context())
	if !ok {
		writeMobileUnauthorized(w, auth.MobileInvalid)
	}
	return principal, ok
}

// logout revokes the calling device. The device comes from the principal;
// a request body is refused rather than read as a target.
func (api mobileAPI) logout(w http.ResponseWriter, r *http.Request) {
	principal, ok := requireMobile(w, r)
	if !ok {
		return
	}
	if n, _ := io.ReadFull(io.LimitReader(r.Body, 1), make([]byte, 1)); n != 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Sign-out takes no request body")
		return
	}
	if err := api.auth.service.RevokeCurrentMobileDevice(r.Context(), principal); err != nil {
		logRequestError(r, "mobile sign-out", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Sign-out could not be saved")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api mobileAPI) session(w http.ResponseWriter, r *http.Request) {
	principal, ok := requireMobile(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"device": viewMobileDevice(*principal.Device), "expires_at": principal.Device.ExpiresAt,
		"owner": map[string]string{"username": principal.Owner.Username}, "two_factor": viewTwoFactor(principal.Owner.MFA)})
}

// twoFactorView is what a device learns of the owner's second factor.
type twoFactorView struct {
	Enabled                  bool       `json:"enabled"`
	ConnectedAt              *time.Time `json:"connected_at,omitempty"`
	RecoveryCodesRemaining   int        `json:"recovery_codes_remaining"`
	RecoveryCodesGeneratedAt *time.Time `json:"recovery_codes_generated_at,omitempty"`
	LastUsedAt               *time.Time `json:"last_used_at,omitempty"`
}

func viewTwoFactor(mfa *auth.ActiveMFA) twoFactorView {
	if mfa == nil {
		return twoFactorView{}
	}
	view := twoFactorView{Enabled: true, RecoveryCodesRemaining: len(mfa.RecoveryHashes), LastUsedAt: mfa.LastUsedAt}
	if !mfa.EnabledAt.IsZero() {
		view.ConnectedAt = &mfa.EnabledAt
	}
	if !mfa.RecoveryCodesGeneratedAt.IsZero() {
		view.RecoveryCodesGeneratedAt = &mfa.RecoveryCodesGeneratedAt
	}
	return view
}

func (api mobileAPI) listDevices(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	devices, err := api.auth.service.MobileDevices(r.Context(), principal.Owner.ID)
	if err != nil {
		logRequestError(r, "list mobile devices", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Devices could not be loaded")
		return
	}
	views := make([]mobileDeviceView, 0, len(devices))
	for _, device := range devices {
		views = append(views, viewMobileDevice(device))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"devices": views})
}

func (api mobileAPI) revokeDevice(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	id := r.PathValue("id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Device id is invalid")
		return
	}
	if err := api.auth.service.RevokeMobileDevice(r.Context(), principal.Owner.ID, id); err != nil {
		logRequestError(r, "revoke mobile device", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Device could not be signed out")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api mobileAPI) revokeAllDevices(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if err := api.auth.service.RevokeAllMobileDevices(r.Context(), principal.Owner.ID); err != nil {
		logRequestError(r, "revoke all mobile devices", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Devices could not be signed out")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
