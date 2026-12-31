package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/auth"
)

type ownerSetting[T any] struct {
	path            string
	title           string
	savedName       string
	unavailableCode string
	conflictMessage string
	load            func(context.Context, string) (T, error)
	describe        func(T) string
	// device builds what a mobile device reads. Without it the setting is
	// closed to devices; changing it always is.
	device func(T) any
}

func (s ownerSetting[T]) register(mux routes, auth authAPI, update sessionHandler, respond func(http.ResponseWriter, *http.Request, T, error)) {
	authorize := auth.authorizeOwnerBrowser
	if s.device != nil {
		authorize = auth.authorizeOwnerBrowserOrMobile
	}
	mux.HandleFunc("GET "+s.path, authorize(s.title, func(w http.ResponseWriter, r *http.Request, id string) {
		value, err := s.load(r.Context(), id)
		if _, call := mobileCaller(r); call == mobileCallVerified && err == nil {
			writeJSON(w, http.StatusOK, s.device(value))
			return
		}
		respond(w, r, value, err)
	}))
	mux.HandleFunc("PUT "+s.path, auth.mutation(auth.authorizeOwnerBrowser(s.title, update)))
}

func (a authAPI) authorizeOwnerBrowser(label string, next sessionHandler) http.HandlerFunc {
	return a.authorizeOwnerPrincipal(label, func(w http.ResponseWriter, r *http.Request, p auth.Principal) { next(w, r, p.Owner.ID) })
}

func (a authAPI) authorizeOwnerPrincipal(label string, next principalHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			writeAPIError(w, http.StatusForbidden, "browser_owner_required", label+" require an owner browser session")
			return
		}
		principal, err := a.service.AuthenticatePrincipal(r.Context(), r)
		if err != nil {
			writePrincipalError(w, err)
			return
		}
		next(w, r, principal)
	}
}

func (s ownerSetting[T]) respond(w http.ResponseWriter, r *http.Request, value T, err error) {
	if err != nil {
		logRequestError(r, strings.ToLower(s.title), err)
		writeAPIError(w, http.StatusServiceUnavailable, s.unavailableCode, s.title+" are unavailable")
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (s ownerSetting[T]) conflict(w http.ResponseWriter, r *http.Request, owner string) {
	message := s.conflictMessage
	if saved, err := s.load(r.Context(), owner); err == nil {
		message += " Saved " + s.savedName + ": " + s.describe(saved) + "."
	}
	writeAPIError(w, http.StatusConflict, "revision_conflict", message)
}
