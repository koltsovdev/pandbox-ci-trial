package apiconnections

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
)

// Response fields that describe the upstream encoding or a body this relay
// rewrites; they would be wrong after decoding and redaction.
var rewrittenResponseHeaders = []string{"Content-Length", "Content-Encoding", "ETag", "Digest", "Content-MD5", "Content-Range", "Accept-Ranges"}

func unknownOutcome(reason string) Response { return Failure(502, reason, "outcome_unknown") }

// dispatch sends the request once, without redirects or retries.
func (h *HTTP) dispatch(request *http.Request, secrets []string, trail *requestTrail) Response {
	phases := newPhaseTracker(trail.stage)
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), phases.trace))
	transport := h.upstreamTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	trail.stage = phases.get()
	if err != nil {
		return dispatchFailure(err, trail.stage)
	}
	defer response.Body.Close()
	trail.stage = "read"
	return readResponse(response, secrets)
}

// Failures before the request was written cannot have reached the upstream.
func dispatchFailure(err error, stage string) Response {
	if errors.Is(err, ErrDestinationDenied) {
		return Failure(403, "destination_denied", "not_dispatched")
	}
	outcome := "outcome_unknown"
	if stage == "dns" || stage == "connect" || stage == "tls" {
		outcome = "not_dispatched"
	}
	return Failure(502, "upstream_"+stage+"_failed", outcome)
}

func readResponse(response *http.Response, secrets []string) Response {
	if response.StatusCode < 200 || response.StatusCode > 599 {
		return unknownOutcome("unsupported_response_status")
	}
	body, reason := decodedBody(response)
	if reason != "" {
		return unknownOutcome(reason)
	}
	headers, body, err := redact(response.Header, body, secrets)
	if err != nil || headerSize(headers) > MaxHeaderBytes || len(body) > MaxBodyBytes {
		return unknownOutcome("response_too_large")
	}
	return Response{Status: response.StatusCode, Headers: headers, Body: body, Outcome: "upstream_response"}
}

// decodedBody returns the bounded identity body or a failure reason.
func decodedBody(response *http.Response) ([]byte, string) {
	reader := io.Reader(response.Body)
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding == "gzip" {
		decoded, err := gzip.NewReader(response.Body)
		if err != nil {
			return nil, "invalid_response_encoding"
		}
		defer decoded.Close()
		reader = decoded
	} else if encoding != "" && encoding != "identity" {
		return nil, "unsupported_response_encoding"
	}
	body, err := io.ReadAll(io.LimitReader(reader, MaxBodyBytes+1))
	if err != nil {
		return nil, "upstream_read_failed"
	}
	if len(body) > MaxBodyBytes {
		return nil, "response_too_large"
	}
	return body, ""
}

// redact removes Pandbox-reserved and credential-bearing fields and every
// materialized secret from the response.
func redact(upstream http.Header, body []byte, secrets []string) (http.Header, []byte, error) {
	headers := cleanHeaders(upstream)
	for _, key := range []string{"Set-Cookie", "X-Pandbox-Error", "X-Pandbox-Request-Id"} {
		headers.Del(key)
	}
	redactor := newSecretRedactor(secrets)
	for key, values := range headers {
		cleanKey, err := redactor.apply([]byte(key), MaxHeaderBytes)
		if err != nil {
			return nil, nil, err
		}
		if string(cleanKey) != key {
			delete(headers, key)
			continue
		}
		for i, value := range values {
			clean, err := redactor.apply([]byte(value), MaxHeaderBytes)
			if err != nil {
				return nil, nil, err
			}
			headers[key][i] = string(clean)
		}
	}
	for _, key := range rewrittenResponseHeaders {
		headers.Del(key)
	}
	body, err := redactor.apply(body, MaxBodyBytes)
	return headers, body, err
}
