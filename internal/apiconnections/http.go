package apiconnections

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

type Request struct {
	ConnectionID string      `json:"api_connection_id"`
	Method       string      `json:"method"`
	Target       string      `json:"target"`
	Headers      http.Header `json:"headers"`
	Body         []byte      `json:"body"`
}
type Response struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
	Body    []byte      `json:"body"`
	Reason  string      `json:"reason,omitempty"`
	Outcome string      `json:"outcome,omitempty"`
}
type RequestIdentity struct{ RequestID, SandboxID, Incarnation, RelayGeneration string }
type HTTP struct {
	Connections *Service
	Policy      DestinationPolicy
	Logger      *slog.Logger
	TLSConfig   *tls.Config
	// Authority must check the installation's current lease at dispatch, not only
	// when the logical channel was originally opened.
	Authority func() bool
}

func Failure(status int, reason, outcome string) Response {
	return Response{Status: status, Headers: http.Header{"Content-Type": {"text/plain; charset=utf-8"}, "X-Pandbox-Error": {reason}}, Body: []byte(reason + "\n"), Reason: reason, Outcome: outcome}
}

// Do authorizes and loads the connection, builds the upstream request, checks
// that nothing changed, dispatches once and returns the redacted response.
func (h *HTTP) Do(ctx context.Context, identity RequestIdentity, allowed []string, input Request) (result Response) {
	trail := newRequestTrail(h.Logger, identity, input)
	trail.log("api_request_started")
	defer func() { trail.finished(result) }()
	if failure := admit(allowed, input); failure != nil {
		return *failure
	}
	connection, token, err := h.Connections.current(ctx, input.ConnectionID)
	trail.revision = connection.Revision
	if err != nil {
		if errors.Is(err, errUnreadableToken) {
			h.Connections.noteProblem(connection, "credential_unreadable")
		}
		return connectionFailure(err)
	}
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	request, secrets, failure := buildRequest(ctx, connection, token, input)
	if failure != nil {
		return *failure
	}
	trail.stage = "dns"
	if failure := h.confirmDispatch(ctx, connection); failure != nil {
		return *failure
	}
	trail.log("api_request_dispatching", "outcome", "may_have_dispatched")
	result = h.dispatch(request, secrets, trail)
	if !errors.Is(ctx.Err(), context.Canceled) {
		h.Connections.observeResponse(connection, result)
	}
	return result
}

// The upstream may use the whole documented request deadline before sending
// response headers; the request context enforces that deadline.
const (
	upstreamHeaderTimeout       = RequestTimeout
	upstreamTLSHandshakeTimeout = 10 * time.Second
)

func (h *HTTP) upstreamTransport() *http.Transport {
	return &http.Transport{Proxy: nil, DialContext: h.Policy.DialContext, TLSClientConfig: h.TLSConfig, DisableKeepAlives: true, ResponseHeaderTimeout: upstreamHeaderTimeout, TLSHandshakeTimeout: upstreamTLSHandshakeTimeout, MaxResponseHeaderBytes: MaxHeaderBytes}
}
func safeMethod(value string) string {
	switch value {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return value
	default:
		return "invalid"
	}
}
func contains(values []string, value string) bool {
	for _, entry := range values {
		if entry == value {
			return true
		}
	}
	return false
}
func headerSize(headers http.Header) int {
	n := 0
	for k, v := range headers {
		n += len(k)
		for _, s := range v {
			n += len(s) + 4
		}
	}
	return n
}
