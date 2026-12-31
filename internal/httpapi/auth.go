package httpapi

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
)

const maxJSONBody = 64 << 10

type authAPI struct {
	service      *auth.Service
	cookieSecure bool
	publicOrigin string
	limiter      *attemptLimiter
	// feedOpens is nil unless Manager has a sink for feed opening samples.
	feedOpens feedopen.Sink
}

func (a authAPI) register(mux routes) {
	mux.HandleFunc("GET /api/v1/auth/status", a.status)
	mux.HandleFunc("POST /api/v1/auth/login", a.mutation(a.login))
	mux.HandleFunc("POST /api/v1/auth/password", a.mutation(a.setPassword))
	mux.HandleFunc("POST /api/v1/auth/password/change", a.mutation(a.requireRecent(a.changePassword)))
	mux.HandleFunc("POST /api/v1/auth/two-factor", a.mutation(a.completeLoginMFA))
	mux.HandleFunc("POST /api/v1/auth/recheck", a.mutation(a.recheck))
	mux.HandleFunc("POST /api/v1/auth/fresh", a.mutation(a.fresh))
	mux.HandleFunc("POST /api/v1/auth/logout", a.mutation(a.logout))
	mux.HandleFunc("GET /api/v1/auth/me", a.me)
	mux.HandleFunc("GET /api/v1/auth/close-preferences", a.ownerOrDevice(a.requireOwner(a.closePreferences), a.closePreferences))
	mux.HandleFunc("PUT /api/v1/auth/close-preferences", a.ownerOrDevice(a.mutation(a.requireOwner(a.saveClosePreferences)), a.saveClosePreferences))
	mux.HandleFunc("POST /api/v1/auth/mfa/setup", a.mutation(a.requireRecent(a.beginMFASetup)))
	mux.HandleFunc("POST /api/v1/auth/mfa/confirm", a.mutation(a.requireRecent(a.confirmMFASetup)))
	mux.HandleFunc("DELETE /api/v1/auth/mfa", a.mutation(a.requireRecent(a.disableMFA)))
	mux.HandleFunc("POST /api/v1/auth/mfa/recovery-codes", a.mutation(a.requireRecent(a.regenerateRecoveryCodes)))
	mux.HandleFunc("GET /api/v1/service-tokens", a.requireOwner(a.listServiceTokens))
	mux.HandleFunc("POST /api/v1/service-tokens", a.mutation(a.requireTokenActionFresh(a.createServiceToken)))
	mux.HandleFunc("DELETE /api/v1/service-tokens/{id}", a.mutation(a.requireOwner(a.revokeServiceToken)))
}

func (a authAPI) status(w http.ResponseWriter, r *http.Request) {
	state, err := a.service.SetupStatus(r.Context())
	if err != nil {
		logRequestError(r, "read owner setup status", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Authentication store is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"initialized": state != "", "setup_state": state})
}

func (a authAPI) login(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &input) || !a.allowAttempt(w, r, input.Username, "login") {
		return
	}
	result, err := a.service.Login(r.Context(), input.Username, input.Password)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.limiter.Success(r, input.Username, "login")
	a.writeLoginResult(w, result)
}

func (a authAPI) setPassword(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Password     string `json:"password"`
		Confirmation string `json:"confirmation"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	grant, err := r.Cookie(auth.SetupCookieName)
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "password_setup_required", "Password setup credential is required")
		return
	}
	result, err := a.service.SetInitialPassword(r.Context(), grant.Value, input.Password, input.Confirmation)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.clearCookie(w, auth.SetupCookieName, "/api/v1/auth")
	a.writeLoginResult(w, result)
}

func (a authAPI) changePassword(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		Password     string `json:"password"`
		Confirmation string `json:"confirmation"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	result, err := a.service.ChangePassword(r.Context(), principal, input.Password, input.Confirmation)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.setSessionCookie(w, result.Token, result.Expires)
	writeJSON(w, http.StatusOK, map[string]any{"owner": result.Owner, "expires_at": result.Expires})
}

func (a authAPI) completeLoginMFA(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	grant, err := r.Cookie(auth.MFAChallengeCookieName)
	if err != nil {
		writeAuthError(w, r, auth.ErrLoginChallengeExpired)
		return
	}
	factor := input.Code
	if factor == "" {
		factor = input.RecoveryCode
	}
	result, err := a.service.CompleteLoginMFA(r.Context(), grant.Value, factor)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.clearCookie(w, auth.MFAChallengeCookieName, "/api/v1/auth")
	a.writeLoginResult(w, result)
}

func (a authAPI) recheck(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	factor := input.Code
	if factor == "" {
		factor = input.RecoveryCode
	}
	result, err := a.service.Recheck(r.Context(), r, factor)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.writeLoginResult(w, result)
}

func (a authAPI) fresh(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Password     string `json:"password"`
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	factor := input.Code
	if factor == "" {
		factor = input.RecoveryCode
	}
	result, err := a.service.VerifyFresh(r.Context(), r, input.Password, factor)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.writeLoginResult(w, result)
}

func (a authAPI) logout(w http.ResponseWriter, r *http.Request) {
	if err := a.service.Logout(r.Context(), r); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not end session")
		return
	}
	a.clearCookie(w, auth.SessionCookieName, "/")
	a.clearCookie(w, auth.SetupCookieName, "/api/v1/auth")
	a.clearCookie(w, auth.MFAChallengeCookieName, "/api/v1/auth")
	w.WriteHeader(http.StatusNoContent)
}

func (a authAPI) me(w http.ResponseWriter, r *http.Request) {
	if rejectAmbiguousBrowserCredential(w, r) {
		return
	}
	principal, err := a.service.PrincipalForMe(r.Context(), r)
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}
	reply := map[string]any{"owner": principal.Owner, "auth": principal}
	// The browser measures feed openings only while this says so.
	if a.feedOpens != nil {
		reply["diagnostics"] = map[string]bool{"feed_open_timing": true}
	}
	writeJSON(w, http.StatusOK, reply)
}

func (a authAPI) beginMFASetup(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	result, err := a.service.BeginMFASetup(r.Context(), principal)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]string{"otpauth_uri": result.OTPAuthURI, "manual_key": result.ManualKey, "qr_png": "data:image/png;base64," + base64.StdEncoding.EncodeToString(result.QRCodePNG)})
}

func (a authAPI) confirmMFASetup(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	result, err := a.service.ConfirmMFASetup(r.Context(), principal, input.Code)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.setSessionCookie(w, result.Token, result.Expires)
	writeJSON(w, http.StatusOK, map[string]any{"owner": result.Owner, "recovery_codes": result.RecoveryCodes})
}

func (a authAPI) disableMFA(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	result, err := a.service.DisableMFA(r.Context(), principal)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	a.setSessionCookie(w, result.Token, result.Expires)
	w.WriteHeader(http.StatusNoContent)
}

func (a authAPI) regenerateRecoveryCodes(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	result, err := a.service.RegenerateRecoveryCodes(r.Context(), principal)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"owner": result.Owner, "recovery_codes": result.RecoveryCodes})
}

func (a authAPI) allowAttempt(w http.ResponseWriter, r *http.Request, owner, scope string) bool {
	if a.limiter.Allow(r, owner, scope) {
		return true
	}
	w.Header().Set("Retry-After", "300")
	writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "Too many authentication attempts")
	return false
}

func (a authAPI) listServiceTokens(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	tokens, err := a.service.ListServiceTokens(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not list service tokens")
		return
	}
	if tokens == nil {
		tokens = []auth.ServiceToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"service_tokens": tokens})
}

func (a authAPI) createServiceToken(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	var input struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	record, token, err := a.service.CreateServiceToken(r.Context(), input.Name, input.Scopes)
	if err != nil {
		writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{"service_token": record, "token": token})
}

func (a authAPI) revokeServiceToken(w http.ResponseWriter, r *http.Request, _ auth.Owner) {
	if err := a.service.RevokeServiceToken(r.Context(), r.PathValue("id")); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "Could not revoke service token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type ownerHandler func(http.ResponseWriter, *http.Request, auth.Owner)
type principalHandler func(http.ResponseWriter, *http.Request, auth.Principal)

func (a authAPI) requireOwner(next ownerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rejectAmbiguousBrowserCredential(w, r) {
			return
		}
		owner, err := a.service.AuthenticateRequest(r.Context(), r)
		if err != nil {
			writePrincipalError(w, err)
			return
		}
		next(w, r, owner)
	}
}
func (a authAPI) requireRecent(next principalHandler) http.HandlerFunc {
	return a.requireBrowserPrincipal(func(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
		if err := a.service.RequireRecent(principal); err != nil {
			writePrincipalError(w, err)
			return
		}
		next(w, r, principal)
	})
}

func (a authAPI) requireBrowserPrincipal(next principalHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rejectAmbiguousBrowserCredential(w, r) {
			return
		}
		principal, err := a.service.AuthenticatePrincipal(r.Context(), r)
		if err != nil {
			writePrincipalError(w, err)
			return
		}
		if principal.Session == nil {
			writeAPIError(w, http.StatusForbidden, "owner_required", "Use an owner browser session")
			return
		}
		next(w, r, principal)
	}
}

// API-connection mutations deliberately return 403 for non-browser credentials.
// Other account endpoints retain their ambiguous_credentials response.
func (a authAPI) ownerBrowserMutation(next principalHandler) http.HandlerFunc {
	browser := a.mutation(a.requireBrowserPrincipal(next))
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			writeAPIError(w, http.StatusForbidden, "owner_required", "Use an owner browser session")
			return
		}
		browser(w, r)
	}
}

func (a authAPI) requireTokenActionFresh(next principalHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rejectAmbiguousBrowserCredential(w, r) {
			return
		}
		principal, err := a.service.AuthenticatePrincipal(r.Context(), r)
		if err == nil {
			err = a.service.RequireTokenActionFresh(principal)
		}
		if err != nil {
			writePrincipalError(w, err)
			return
		}
		next(w, r, principal)
	}
}

func (a authAPI) mutation(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rejectAmbiguousBrowserCredential(w, r) {
			return
		}
		if !a.validOrigin(r) {
			writeAPIError(w, http.StatusForbidden, "origin_forbidden", "Request origin is not trusted")
			return
		}
		next(w, r)
	}
}

func rejectAmbiguousBrowserCredential(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		return false
	}
	writeAPIError(w, http.StatusBadRequest, "ambiguous_credentials", "Account endpoints use browser credentials only")
	return true
}
func (a authAPI) validOrigin(r *http.Request) bool {
	if a.publicOrigin == "" {
		return true
	}
	origin := strings.TrimSuffix(strings.TrimSpace(r.Header.Get("Origin")), "/")
	want := strings.TrimSuffix(a.publicOrigin, "/")
	if origin == "" || origin != want {
		return false
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Scheme != "" && parsed.Host != ""
}

func (a authAPI) writeLoginResult(w http.ResponseWriter, result auth.LoginResult) {
	switch result.NextAction {
	case auth.NextSetPassword:
		a.setLimitedCookie(w, auth.SetupCookieName, result.GrantToken, result.Expires)
	case auth.NextVerifyMFA:
		a.setLimitedCookie(w, auth.MFAChallengeCookieName, result.GrantToken, result.Expires)
	case auth.NextAuthenticated:
		a.setSessionCookie(w, result.Token, result.Expires)
	}
	writeJSON(w, http.StatusOK, map[string]any{"next_action": result.NextAction, "owner": result.Owner, "expires_at": result.Expires})
}

func (a authAPI) setLimitedCookie(w http.ResponseWriter, name, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: token, Path: "/api/v1/auth", Expires: expires, HttpOnly: true, Secure: a.cookieSecure, SameSite: http.SameSiteStrictMode})
}
func (a authAPI) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: auth.SessionCookieName, Value: token, Path: "/", Expires: expires, HttpOnly: true, Secure: a.cookieSecure, SameSite: http.SameSiteStrictMode})
}
func (a authAPI) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: path, MaxAge: -1, HttpOnly: true, Secure: a.cookieSecure, SameSite: http.SameSiteStrictMode})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	return decodeJSONLimit(w, r, destination, maxJSONBody)
}

func decodeJSONLimit(w http.ResponseWriter, r *http.Request, destination any, limit int64) bool {
	return decodeJSONWithin(w, r, destination, limit, nil)
}

// decodeOptionalJSON decodes an optional JSON body: a request with no body
// bytes at all (whatever its Content-Type or framing, an empty chunked body
// too) has none and leaves destination as it is; a body that is present is
// read as decodeJSON reads one.
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	body := bufio.NewReader(r.Body)
	if _, err := body.Peek(1); errors.Is(err, io.EOF) {
		return true
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{body, r.Body}
	return decodeJSON(w, r, destination)
}

// decodeJSONWithin is decodeJSONLimit whose body over the limit is answered
// by tooLarge (nil: invalid_json, like any unreadable body).
func decodeJSONWithin(w http.ResponseWriter, r *http.Request, destination any, limit int64, tooLarge func()) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	over := func(err error) bool {
		var exceeded *http.MaxBytesError
		if tooLarge != nil && errors.As(err, &exceeded) {
			tooLarge()
			return true
		}
		return false
	}
	if err := decoder.Decode(destination); err != nil {
		if !over(err) {
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "Request body must be valid JSON")
		}
		return false
	}
	// The bound covers what follows the value too (such as whitespace).
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if !over(err) {
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "Request body must contain one JSON value")
		}
		return false
	}
	return true
}

func writePrincipalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrMFARequired):
		writeAPIError(w, http.StatusForbidden, "mfa_required", "Verify your identity to continue")
	case errors.Is(err, auth.ErrRecentAuthRequired):
		writeAPIError(w, http.StatusForbidden, "recent_auth_required", "Fresh authentication is required")
	default:
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
	}
}
func writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrAlreadyConfigured):
		writeAPIError(w, http.StatusConflict, "already_configured", err.Error())
	case errors.Is(err, auth.ErrSetupRequired):
		writeAPIError(w, http.StatusForbidden, "password_setup_required", err.Error())
	case errors.Is(err, auth.ErrMFARequired):
		writeAPIError(w, http.StatusForbidden, "mfa_required", err.Error())
	case errors.Is(err, auth.ErrRecentAuthRequired):
		writeAPIError(w, http.StatusForbidden, "recent_auth_required", err.Error())
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "300")
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", err.Error())
	case errors.Is(err, auth.ErrInvalidSession):
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
	case errors.Is(err, auth.ErrLoginChallengeExpired):
		writeAPIError(w, http.StatusUnauthorized, "login_challenge_expired", "Sign-in verification expired. Sign in again to get a new verification challenge.")
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeAPIError(w, http.StatusUnauthorized, "invalid_credentials", "Authentication credential is invalid")
	case errors.Is(err, auth.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Authentication request is invalid")
	case errors.Is(err, auth.ErrConflict):
		writeAPIError(w, http.StatusConflict, "auth_conflict", "Authentication state changed; retry the flow")
	default:
		logRequestError(r, "authentication request", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Authentication service is unavailable")
	}
}
func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (a authAPI) closePreferences(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	enabled, err := a.service.DeleteOnLastTab(r.Context(), owner.ID)
	if err != nil {
		logRequestError(r, "read close preferences", err)
		writeAPIError(w, 503, "preferences_unavailable", "Close preferences could not be loaded")
		return
	}
	writeJSON(w, 200, mobileview.ClosePreferences{DeleteSandboxOnLastTab: enabled})
}

func (a authAPI) saveClosePreferences(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var input struct {
		Enabled *bool `json:"delete_sandbox_on_last_tab"`
	}
	if !a.decodeChange(w, r, &input) {
		return
	}
	if input.Enabled == nil {
		writeAPIError(w, 400, "invalid_request", "delete_sandbox_on_last_tab is required")
		return
	}
	principal, _ := mobileCaller(r)
	err := a.service.SetDeleteOnLastTab(r.Context(), owner.ID, principal.Device, *input.Enabled)
	var rejected *auth.MobileAuthError
	if errors.As(err, &rejected) {
		writeMobileUnauthorized(w, rejected.Reason)
		return
	}
	if err != nil {
		logRequestError(r, "save close preferences", err)
		writeAPIError(w, 503, "preferences_unavailable", "Close preference could not be saved")
		return
	}
	writeJSON(w, 200, mobileview.ClosePreferences{DeleteSandboxOnLastTab: *input.Enabled})
}
