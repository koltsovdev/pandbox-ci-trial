package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

type ownerSetting[T any] struct {
	path            string
	title           string
	savedName       string
	unavailableCode string
	conflictMessage string
	load            func(context.Context, string) (T, error)
	describe        func(T) string
	// view builds what the browser reads; without it that is the value itself.
	view func(T) any
	// device builds what a mobile device reads. Without it the setting is
	// closed to devices.
	device func(T) any
	// changed tells the owner's devices to read the setting again. With it a
	// device may also change the setting.
	changed func(owner string)
}

func (s ownerSetting[T]) register(mux routes, auth authAPI, update sessionHandler) {
	authorize := auth.authorizeOwnerBrowser
	if s.device != nil {
		authorize = auth.authorizeOwnerBrowserOrMobile
	}
	mux.HandleFunc("GET "+s.path, authorize(s.title, func(w http.ResponseWriter, r *http.Request, id string) {
		value, err := s.load(r.Context(), id)
		s.respond(w, r, value, err)
	}))
	put := auth.mutation(auth.authorizeOwnerBrowser(s.title, update))
	if s.changed != nil {
		put = ownerOrMobile(put, update)
	}
	mux.HandleFunc("PUT "+s.path, put)
}

// notify follows a write that returned err. A write whose result is not known
// is told of too: it only asks to read again.
func (s ownerSetting[T]) notify(owner string, err error) {
	tellSaved(s.changed, owner, err)
}

func tellSaved(changed func(owner string), owner string, err error) {
	if changed != nil && writeoutcome.MayHaveSaved(err) {
		changed(owner)
	}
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
	var answer any = value
	if _, call := mobileCaller(r); call == mobileCallVerified && s.device != nil {
		answer = s.device(value)
	} else if s.view != nil {
		answer = s.view(value)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, answer)
}

func (s ownerSetting[T]) conflict(w http.ResponseWriter, r *http.Request, owner string) {
	message := s.conflictMessage
	if saved, err := s.load(r.Context(), owner); err == nil {
		message += " Saved " + s.savedName + ": " + s.describe(saved) + "."
	}
	writeAPIError(w, http.StatusConflict, "revision_conflict", message)
}
