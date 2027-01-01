package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

// mobileCall is what a handler knows about a request's mobile credential.
type mobileCall int

const (
	notMobileCall mobileCall = iota
	mobileCallVerified
	mobileCallInconsistent
)

// mobileCaller is the only way a handler learns that a request comes from a
// mobile device: from the principal and the kind mobileGate put into the
// context, never from a header. Both must be there, and the route must be
// open to mobile devices; any other combination is inconsistent and is
// refused. Service-token scopes do not apply to a mobile principal.
func mobileCaller(r *http.Request) (auth.Principal, mobileCall) {
	ctx := r.Context()
	principal, hasPrincipal := mobilePrincipalFrom(ctx)
	mobileKind := requestAuthKind(ctx) == authMobile
	if !hasPrincipal && !mobileKind && ctx.Value(mobilePrincipalKey{}) == nil {
		return auth.Principal{}, notMobileCall
	}
	if hasPrincipal && mobileKind && mobileRouteAccess(r.Pattern) == mobileOpen {
		return principal, mobileCallVerified
	}
	return auth.Principal{}, mobileCallInconsistent
}

var errInconsistentMobileCall = errors.New("mobile kind and principal disagree, or the route is not open")

func refuseInconsistentMobile(w http.ResponseWriter, r *http.Request) {
	logRequestError(r, "authorize mobile request", errInconsistentMobileCall)
	writeAPIError(w, http.StatusForbidden, "mobile_route_forbidden", "This action is not available from the mobile app")
}

// authorizeOwnerBrowserOrMobile is authorizeOwnerBrowser for the few
// owner-only routes the mobile app also reads. A
// verified mobile request passes with its owner; every other request is
// decided by authorizeOwnerBrowser exactly as before.
func (a authAPI) authorizeOwnerBrowserOrMobile(label string, next sessionHandler) http.HandlerFunc {
	return ownerOrMobile(a.authorizeOwnerBrowser(label, next), next)
}

func ownerOrMobile(browser http.HandlerFunc, next sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch principal, call := mobileCaller(r); call {
		case mobileCallVerified:
			next(w, r, principal.Owner.ID)
		case mobileCallInconsistent:
			refuseInconsistentMobile(w, r)
		default:
			browser(w, r)
		}
	}
}

// ownerOrDevice is ownerOrMobile for a handler that takes the owner.
func (a authAPI) ownerOrDevice(browser http.HandlerFunc, next ownerHandler) http.HandlerFunc {
	return principalOrMobile(browser, func(w http.ResponseWriter, r *http.Request, p auth.Principal) { next(w, r, p.Owner) })
}

// questionMutation keeps the original browser credential and Origin errors.
// Only the mobile gate can supply a verified owner without a browser cookie.
func (a authAPI) questionMutation(next principalHandler) http.HandlerFunc {
	return principalOrMobile(a.mutation(a.authorizeOwnerPrincipal("Questions", next)), next)
}

// ownerBrowserMutationOrMobile is for browser mutations a device may also
// make: dictation and the API connections. A verified mobile request
// passes with its principal: the gate checked the device, which has no
// cookie or Origin to check. Every other request is decided by
// ownerBrowserMutation exactly as before.
func (a authAPI) ownerBrowserMutationOrMobile(next principalHandler) http.HandlerFunc {
	return principalOrMobile(a.ownerBrowserMutation(next), next)
}

func principalOrMobile(browser http.HandlerFunc, next principalHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch principal, call := mobileCaller(r); call {
		case mobileCallVerified:
			next(w, r, principal)
		case mobileCallInconsistent:
			refuseInconsistentMobile(w, r)
		default:
			browser(w, r)
		}
	}
}

// requestFailure is an endpoint error or a device whose sign-in ended.
type requestFailure interface{ write(http.ResponseWriter) }

// deviceSignedOut refuses a device the way the gate does.
type deviceSignedOut auth.MobileInvalidReason

func (reason deviceSignedOut) write(w http.ResponseWriter) {
	writeMobileUnauthorized(w, auth.MobileInvalidReason(reason))
}

// decodeChange reads the body of a change. The owner may have revoked the
// device meanwhile, so it is checked again before anything is written.
func (a authAPI) decodeChange(w http.ResponseWriter, r *http.Request, input any) bool {
	return decodeJSON(w, r, input) && !writeDeviceRefusal(w, a.deviceMayWrite(r)(r.Context()))
}

// deviceRefusal is the answer to a device that may no longer write.
type deviceRefusal struct{ requestFailure }

func (deviceRefusal) Error() string { return "the device may no longer write" }

// signedOut: the sign-in ended, unlike a check that failed.
func (d deviceRefusal) signedOut() bool {
	_, ended := d.requestFailure.(deviceSignedOut)
	return ended
}

// deviceMayWrite checks the device again when it is called, for a service that
// writes some time after the request came in. A browser always passes.
func (a authAPI) deviceMayWrite(r *http.Request) func(context.Context) error {
	return func(ctx context.Context) error {
		if principal, call := mobileCaller(r); call == mobileCallVerified {
			if refusal := a.recheckDevice(r.WithContext(ctx), principal); refusal != nil {
				return deviceRefusal{refusal}
			}
		}
		return nil
	}
}

// writeDeviceRefusal answers err when it is a deviceRefusal.
func writeDeviceRefusal(w http.ResponseWriter, err error) bool {
	var refusal deviceRefusal
	if !errors.As(err, &refusal) {
		return false
	}
	refusal.write(w)
	return true
}

// recheckDevice checks again after receiving the body and before spending
// the owner's OpenAI key or committing the device's change.
func (a authAPI) recheckDevice(r *http.Request, principal auth.Principal) requestFailure {
	if a.service.MobileDeviceExpired(principal) {
		return deviceSignedOut(auth.MobileExpired)
	}
	ctx, cancel := context.WithTimeout(r.Context(), mobileRevalidateTimeout)
	defer cancel()
	err := a.service.RevalidateMobile(ctx, principal)
	var rejected *auth.MobileAuthError
	switch {
	case errors.As(err, &rejected):
		return deviceSignedOut(rejected.Reason)
	case a.service.MobileDeviceExpired(principal):
		return deviceSignedOut(auth.MobileExpired)
	case err != nil:
		logRequestError(r, "recheck mobile device", err)
		return errAuthenticationUnavailable
	}
	return nil
}

const (
	// mobileStreamsPerDevice bounds the event streams one device holds open:
	// room for several Mac windows, not for an unbounded number.
	mobileStreamsPerDevice = 8
	// mobileUploadsPerDevice bounds the file uploads one device has in
	// progress: each body is held in memory (up to session.MaxUploadBytes)
	// until the session is checked.
	mobileUploadsPerDevice = 2
	// A streaming device is rechecked every mobileRevalidateEvery, each
	// recheck within mobileRevalidateTimeout, and a write to it is bounded
	// by mobileWriteBudget: a revoked device loses its stream within their
	// sum (mobileRevocationBound), a slow client included.
	mobileRevalidateEvery   = 5 * time.Second
	mobileRevalidateTimeout = 2 * time.Second
	mobileWriteBudget       = 3 * time.Second
	mobileRevocationBound   = mobileRevalidateEvery + mobileRevalidateTimeout + mobileWriteBudget
)

// deviceSlots counts the streams each device holds open.
type deviceSlots struct {
	mu    sync.Mutex
	limit int
	used  map[string]int
}

func newDeviceSlots(limit int) *deviceSlots {
	return &deviceSlots{limit: limit, used: map[string]int{}}
}

// acquire takes a slot for the device; release returns it once.
func (s *deviceSlots) acquire(device string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used[device] >= s.limit {
		return nil, false
	}
	s.used[device]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.used[device]--; s.used[device] <= 0 {
				delete(s.used, device)
			}
		})
	}, true
}

// mobileStreamSlots and mobileUploadSlots are shared by every handler of
// this process.
var (
	mobileStreamSlots = newDeviceSlots(mobileStreamsPerDevice)
	mobileUploadSlots = newDeviceSlots(mobileUploadsPerDevice)
)
