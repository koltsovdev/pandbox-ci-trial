package apiconnections

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// requestTrail records one request's diagnostics; stage and revision advance
// as the request proceeds and appear in every later event.
type requestTrail struct {
	logger   *slog.Logger
	identity RequestIdentity
	id       string
	method   string
	revision int64
	stage    string
	started  time.Time
}

func newRequestTrail(logger *slog.Logger, identity RequestIdentity, input Request) *requestTrail {
	id := input.ConnectionID
	if !ValidID(id) {
		id = "invalid"
	}
	return &requestTrail{logger: logger, identity: identity, id: id, method: safeMethod(input.Method), stage: "authorization", started: time.Now()}
}
func (t *requestTrail) log(event string, extra ...any) {
	attrs := []any{"event", event, "request_id", t.identity.RequestID, "sandbox_id", t.identity.SandboxID, "runtime_incarnation", t.identity.Incarnation, "relay_generation", t.identity.RelayGeneration, "api_connection_id", t.id, "api_connection_revision", t.revision, "method", t.method, "stage", t.stage}
	t.logger.Info("API request", append(attrs, extra...)...)
}
func (t *requestTrail) finished(result Response) {
	t.log("api_request_finished", "outcome", result.Outcome, "reason_code", result.Reason, "upstream_status", result.Status, "duration_ms", time.Since(t.started).Milliseconds(), "bytes", len(result.Body))
}

func notDispatched(status int, reason string) *Response {
	failure := Failure(status, reason, "not_dispatched")
	return &failure
}

// admit checks the Sandbox's assignment and the request size before any read.
func admit(allowed []string, input Request) *Response {
	if !ValidID(input.ConnectionID) || !contains(allowed, input.ConnectionID) {
		return notDispatched(403, "access_denied")
	}
	if len(input.Body) > MaxBodyBytes || len(input.Target) > MaxTargetBytes || headerSize(input.Headers) > MaxHeaderBytes {
		return notDispatched(413, "request_too_large")
	}
	return nil
}
func connectionFailure(err error) Response {
	if errors.Is(err, ErrNotFound) {
		return *notDispatched(410, "connection_deleted")
	}
	if errors.Is(err, ErrDisconnected) {
		return *notDispatched(http.StatusConflict, "connection_disconnected")
	}
	if errors.Is(err, ErrConflict) {
		return *notDispatched(409, "connection_changed")
	}
	return *notDispatched(503, "connection_unavailable")
}

// buildRequest materializes the upstream request and the secrets to redact.
func buildRequest(ctx context.Context, connection Connection, token string, input Request) (*http.Request, []string, *Response) {
	base, err := ParseBaseURL(connection.BaseURL)
	if err != nil {
		return nil, nil, notDispatched(400, "destination_denied")
	}
	if tokenMarkerOutsideHeaders(input) {
		return nil, nil, failureWithHint(400, ReasonTokenMarkerOutsideHeaders, tokenMarkerHint)
	}
	target, err := requestURL(base, input.Target)
	if err != nil {
		return nil, nil, notDispatched(400, "invalid_request")
	}
	request, err := http.NewRequestWithContext(ctx, input.Method, target.String(), io.NopCloser(bytes.NewReader(input.Body)))
	if err != nil || safeMethod(input.Method) != input.Method {
		return nil, nil, notDispatched(400, "invalid_request")
	}
	request.ContentLength = int64(len(input.Body))
	if len(input.Body) == 0 {
		request.Body = nil
	}
	request.Host = base.Host
	secrets, err := prepareHeaders(request, input.Headers, token)
	if errors.Is(err, errSizeExceeded) {
		return nil, nil, notDispatched(413, "request_too_large")
	}
	if err != nil {
		return nil, nil, headerFailure(err)
	}
	return request, secrets, nil
}

// confirmDispatch runs after all local preparation. Deletion and rotation are
// effective at the new-call boundary; an already dispatched call may finish on
// its version.
func (h *HTTP) confirmDispatch(ctx context.Context, connection Connection) *Response {
	if err := h.Connections.ConfirmRevision(ctx, connection.ID, connection.Revision); err != nil {
		failure := connectionFailure(err)
		return &failure
	}
	if ctx.Err() != nil || h.Authority == nil || !h.Authority() {
		return notDispatched(503, "authority_lost")
	}
	return nil
}
