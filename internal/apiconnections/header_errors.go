package apiconnections

import (
	"errors"
	"net/http"
)

// Rejected headers get a reason code and one hint line in the body. The hint
// names a header at most; it never contains a header value, the token or a
// decoded credential, and it is not logged.
const (
	ReasonInvalidHeaders   = "invalid_headers"
	ReasonInvalidBasicAuth = "invalid_basic_auth"
)

const (
	basicAuthHint   = "Authorization: Basic must be base64(user:password); put the marker inside it, e.g. curl -u '{{TOKEN}}:password' with the user and password from the connection's Documentation."
	tokenMarkerHint = "The Manager substitutes {{TOKEN}} only in request headers; send it in the header that the connection's Documentation names, e.g. -H 'Authorization: Bearer {{TOKEN}}' or curl -u '{{TOKEN}}:password'."
)

var errInvalidBasicAuth = errors.New(ReasonInvalidBasicAuth)

// invalidHeaderError names the rejected header. An empty name means the field
// name itself is invalid, so it is not echoed.
type invalidHeaderError struct{ name string }

func (e *invalidHeaderError) Error() string { return ReasonInvalidHeaders }

func invalidHeader(name string) error {
	return &invalidHeaderError{name: http.CanonicalHeaderKey(name)}
}

func failureWithHint(status int, reason, hint string) *Response {
	failure := notDispatched(status, reason)
	if hint != "" {
		failure.Body = []byte(reason + "\n" + hint + "\n")
	}
	return failure
}

// headerFailure maps a header validation error to its reason and hint.
func headerFailure(err error) *Response {
	if errors.Is(err, errInvalidBasicAuth) {
		return failureWithHint(400, ReasonInvalidBasicAuth, basicAuthHint)
	}
	var named *invalidHeaderError
	if errors.As(err, &named) {
		if named.name == "" {
			return failureWithHint(400, ReasonInvalidHeaders, "A header name is not a valid HTTP field name.")
		}
		return failureWithHint(400, ReasonInvalidHeaders, "Rejected header: "+named.name+".")
	}
	return notDispatched(400, ReasonInvalidHeaders)
}
