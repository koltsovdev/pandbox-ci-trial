package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/koltsovdev/pandbox/internal/auth"
)

const authMobile = "mobile_device"

type mobilePrincipalKey struct{}

// mobilePrincipalFrom returns the principal the gate authenticated. Handlers
// take the mobile principal only from here and never parse the header again.
func mobilePrincipalFrom(ctx context.Context) (auth.Principal, bool) {
	principal, ok := ctx.Value(mobilePrincipalKey{}).(auth.Principal)
	return principal, ok && principal.Type == auth.CredentialMobile && principal.Device != nil
}

// mobileAccessAvailable: mobile sign-in and mobile tokens work only when the
// installation's public origin is HTTPS. TLS ends at the proxy, so this is a
// property of the configuration, not of the request.
func mobileAccessAvailable(publicOrigin string) bool {
	origin, err := url.Parse(publicOrigin)
	return err == nil && origin.Scheme == "https" && origin.Host != ""
}

// mobileGate stands in front of every route. A request that carries no
// mobile-family credential passes through untouched, so browser and service
// requests behave as before. A request that carries one is decided here,
// before routing: by the exact registered pattern the ServeMux would pick.
// Order: config and sign-in are passed on (config ignores credentials,
// sign-in refuses them with 400 itself); header shape (400); token shape
// (401); availability (403, before any read); HEAD, non-canonical path or a
// route not open (403); authentication (401 or 503); expiry again after the
// record of last use (401).
type mobileGate struct {
	service   *auth.Service
	mux       *http.ServeMux
	available bool
	next      http.Handler
}

func (g mobileGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !carriesMobileCredential(r) {
		g.next.ServeHTTP(w, r)
		return
	}
	// Device responses are private even when authentication fails.
	w.Header().Set("Cache-Control", "no-store")
	_, pattern := g.mux.Handler(r)
	access := mobileRouteAccess(pattern)
	// Config reads no credential and answers any method ServeMux maps to it,
	// HEAD included. Sign-in refuses every credential itself with 400, before
	// it reads the body; the gate does not answer for it.
	if access == mobileIgnoresCredentials || access == mobileRejectsCredentials {
		g.next.ServeHTTP(w, r)
		return
	}
	token, ok := mobileBearer(r)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "invalid_authorization", "Send one Authorization header: Bearer and the token")
		return
	}
	if hasAuthCookie(r) {
		writeAPIError(w, http.StatusBadRequest, "ambiguous_credentials", "Use either a browser session or a device token")
		return
	}
	if !auth.WellFormedMobileToken(token) {
		writeMobileUnauthorized(w, auth.MobileInvalid)
		return
	}
	if !g.available || g.service == nil {
		writeAPIError(w, http.StatusForbidden, "mobile_unavailable", "Mobile access requires an HTTPS public origin")
		return
	}
	if access != mobileOpen || r.Method == http.MethodHead || !canonicalPath(r.URL.Path) {
		writeAPIError(w, http.StatusForbidden, "mobile_route_forbidden", "This action is not available from the mobile app")
		return
	}
	principal, err := g.service.AuthenticateMobile(r.Context(), token)
	var rejected *auth.MobileAuthError
	if errors.As(err, &rejected) {
		writeMobileUnauthorized(w, rejected.Reason)
		return
	}
	if err != nil {
		logRequestError(r, "authenticate mobile device", err)
		writeAPIError(w, http.StatusServiceUnavailable, "dependency_unavailable", "Authentication service is unavailable")
		return
	}
	// The fixed expiry bounds everything from here on, the record of last use
	// included. A failed record does not fail the request.
	ctx, cancel := context.WithDeadline(r.Context(), principal.Device.ExpiresAt)
	defer cancel()
	_ = g.service.RecordMobileDeviceUse(ctx, principal)
	// The record may have waited on storage. Expiry is asked again by the
	// clock, not by ctx.Err(): a client that went away is not an expired device.
	if g.service.MobileDeviceExpired(principal) {
		writeMobileUnauthorized(w, auth.MobileExpired)
		return
	}
	ctx = context.WithValue(context.WithValue(ctx, mobilePrincipalKey{}, principal), requestAuthKindKey{}, authMobile)
	r = r.WithContext(ctx)
	if !journaledRoute(pattern) {
		g.next.ServeHTTP(w, r)
		return
	}
	journal := &mobileJournal{ResponseWriter: w}
	g.next.ServeHTTP(journal, r)
	journal.record(r, pattern, principal.Device)
}

// carriesMobileCredential reports whether any Authorization value holds a
// mobile-family token, whatever its scheme, position or list, and whether
// SP or HTAB separates it. The family is decided by the token itself, before
// its form is checked; mobileBearer then reads the header strictly.
func carriesMobileCredential(r *http.Request) bool {
	for _, value := range r.Header.Values("Authorization") {
		for _, word := range strings.FieldsFunc(value, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
			if auth.IsMobileToken(word) {
				return true
			}
		}
	}
	return false
}

// mobileBearer accepts exactly one Authorization header holding the Bearer
// scheme (any case) and one token without spaces or commas.
func mobileBearer(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, found := strings.Cut(strings.TrimSpace(values[0]), " ")
	token = strings.TrimLeft(token, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return "", false
	}
	return token, true
}

func hasAuthCookie(r *http.Request) bool {
	for _, name := range []string{auth.SessionCookieName, auth.SetupCookieName, auth.MFAChallengeCookieName} {
		if _, err := r.Cookie(name); err == nil {
			return true
		}
	}
	return false
}

// canonicalPath is the form ServeMux serves without a redirect; a mobile
// token is never sent on to a redirect.
func canonicalPath(value string) bool {
	if value == "" || value[0] != '/' {
		return false
	}
	clean := path.Clean(value)
	if strings.HasSuffix(value, "/") && clean != "/" {
		clean += "/"
	}
	return clean == value
}

func writeMobileUnauthorized(w http.ResponseWriter, reason auth.MobileInvalidReason) {
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{
		"code": "unauthorized", "message": "Sign in on this device again", "reason": string(reason)}})
}
