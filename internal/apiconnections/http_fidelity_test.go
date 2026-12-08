package apiconnections

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func privateAPIHTTP(t *testing.T, handler http.HandlerFunc) (HTTP, Connection) {
	t.Helper()
	service, _ := fixtureService(t)
	base, tls, resolver := privateUpstream(t, handler)
	connection := savedConnection(t, service, base)
	return HTTP{Connections: service, Policy: DestinationPolicy{Resolver: resolver}, TLSConfig: tls, Logger: service.logger, Authority: func() bool { return true }}, connection
}

func TestHTTPPreservesEncodedProjectPathAndIdempotencyKeys(t *testing.T) {
	observed := make(chan *http.Request, 1)
	client, connection := privateAPIHTTP(t, func(w http.ResponseWriter, request *http.Request) {
		observed <- request.Clone(request.Context())
		w.WriteHeader(http.StatusCreated)
	})
	headers := http.Header{"Idempotency-Key": {"request-1235"}, "X-Idempotency-Key": {"custom-request-1235"}}
	response := client.Do(t.Context(), RequestIdentity{RequestID: "fidelity"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "POST", Target: "/v4/projects/group%2Fproject/issues?page=2", Headers: headers, Body: []byte("payload")})
	if response.Status != http.StatusCreated {
		t.Fatalf("dispatch failed: %d %s", response.Status, response.Reason)
	}
	request := <-observed
	if request.RequestURI != "/api/v4/projects/group%2Fproject/issues?page=2" {
		t.Fatal("upstream path encoding changed", request.RequestURI)
	}
	for key, values := range headers {
		if request.Header.Get(key) != values[0] {
			t.Fatalf("upstream did not receive unchanged %s", key)
		}
	}
}

func TestHTTPDoesNotReplayIdempotentPOSTAfterLostResponse(t *testing.T) {
	var calls atomic.Int32
	client, connection := privateAPIHTTP(t, func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Header.Get("Idempotency-Key") != "request-1235" {
			t.Error("idempotency key was not forwarded")
		}
		socket, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = socket.Close()
	})
	response := client.Do(t.Context(), RequestIdentity{RequestID: "lost-response"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "POST", Target: "/mutate", Headers: http.Header{"Idempotency-Key": {"request-1235"}}, Body: []byte("business effect")})
	if response.Status != http.StatusBadGateway || response.Outcome != "outcome_unknown" || calls.Load() != 1 {
		t.Fatalf("lost response was replayed or misclassified: status=%d outcome=%s calls=%d", response.Status, response.Outcome, calls.Load())
	}
}

func TestHTTPForwardsTemplateTextAndRejectsTokenMarkersOutsideHeaders(t *testing.T) {
	observed := make(chan string, 4)
	client, connection := privateAPIHTTP(t, func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		observed <- request.URL.RawQuery + " " + string(body)
	})
	sendTyped := func(contentType, target, body string) Response {
		headers := http.Header{"Authorization": {"Bearer {{TOKEN}}"}, "Content-Type": {contentType}}
		return client.Do(t.Context(), RequestIdentity{RequestID: "marker"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "POST", Target: target, Headers: headers, Body: []byte(body)})
	}
	send := func(target, body string) Response { return sendTyped("text/plain", target, body) }
	for _, literal := range [][2]string{{"/render?q={{user}}", `{"template":"Hello {{name}}","shell":"${HOME}"}`}, {"/render", "{{#each items}}{{this}}{{/each}}"}} {
		if response := send(literal[0], literal[1]); response.Status != http.StatusOK {
			t.Fatalf("template text %q was not forwarded: %d %s", literal, response.Status, response.Reason)
		}
		if got := <-observed; !strings.HasSuffix(got, " "+literal[1]) {
			t.Fatalf("template text changed in transit: %q", got)
		}
	}
	for _, attempt := range [][2]string{{"/a", "token={{TOKEN}}"}, {"/a", "Bearer ${TOKEN}"}, {"/a?t={{ token }}", ""}, {"/a?t=%7B%7BTOKEN%7D%7D", ""}, {"/a?t=$%7BTOKEN%7D", ""}} {
		response := send(attempt[0], attempt[1])
		if response.Status != http.StatusBadRequest || response.Reason != ReasonTokenMarkerOutsideHeaders || response.Outcome != "not_dispatched" {
			t.Fatalf("substitution attempt %q: %d %s %s", attempt, response.Status, response.Reason, response.Outcome)
		}
	}
	// A form body is decoded like a query, including next to a malformed pair.
	for _, body := range []string{"token=%7B%7BTOKEN%7D%7D", "bad=%zz&t=%24%7B+token%7D", "%7B%7Btoken%7D%7D=1"} {
		response := sendTyped("application/x-www-form-urlencoded; charset=utf-8", "/a", body)
		if response.Status != http.StatusBadRequest || response.Reason != ReasonTokenMarkerOutsideHeaders || response.Outcome != "not_dispatched" {
			t.Fatalf("encoded form body %q: %d %s %s", body, response.Status, response.Reason, response.Outcome)
		}
	}
	if len(observed) != 0 {
		t.Fatal("a token marker outside headers reached the upstream")
	}
	// Any other body is opaque: its percent escapes are forwarded verbatim.
	opaque := `{"link":"https://example/?q=%7B%7BTOKEN%7D%7D"}`
	if response := sendTyped("application/json", "/render", opaque); response.Status != http.StatusOK {
		t.Fatalf("opaque body was not forwarded: %d %s", response.Status, response.Reason)
	}
	if got := <-observed; got != " "+opaque {
		t.Fatalf("opaque body changed in transit: %q", got)
	}
}

// A slow upstream may use the documented request deadline before its headers;
// a shorter transport bound would turn a running mutation into outcome_unknown.
func TestUpstreamHeaderWaitMatchesDocumentedRequestDeadline(t *testing.T) {
	transport := (&HTTP{}).upstreamTransport()
	if wait := transport.ResponseHeaderTimeout; wait != 0 && wait < RequestTimeout {
		t.Fatalf("upstream header wait %s is shorter than the %s request deadline", wait, RequestTimeout)
	}
	if transport.TLSHandshakeTimeout <= 0 || transport.TLSHandshakeTimeout >= RequestTimeout {
		t.Fatal("TLS handshake must stay bounded inside the request deadline", transport.TLSHandshakeTimeout)
	}
}
