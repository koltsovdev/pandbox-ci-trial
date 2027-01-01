package apiconnections

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestHeaderTokenExpansionIsRejectedBeforeDispatch(t *testing.T) {
	service, _ := fixtureService(t)
	token := strings.Repeat("s", MaxTokenBytes)
	connection, err := service.Save(t.Context(), Browser(), "", Input{Name: "API", BaseURL: "https://api.example/", Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &fixedResolver{ips: []netip.Addr{netip.MustParseAddr("10.42.0.5")}}
	outbound := HTTP{Connections: service, Policy: DestinationPolicy{Resolver: resolver}, Logger: service.logger, Authority: func() bool { return true }}
	for _, headers := range []http.Header{
		{"X-API-Key": {strings.Repeat("{{TOKEN}}", 5)}},
		{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("{{TOKEN}}", 4)+":token"))}},
		{"X-First": {"{{TOKEN}}"}, "X-Second": {"{{TOKEN}}"}, "X-Third": {"{{TOKEN}}"}, "X-Fourth": {"{{TOKEN}}"}},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		response := outbound.Do(ctx, RequestIdentity{RequestID: "expanded"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "GET", Target: "/status", Headers: headers})
		cancel()
		if response.Status != 413 || response.Reason != "request_too_large" || response.Outcome != "not_dispatched" {
			t.Fatalf("expanded headers admitted: %d %s", response.Status, response.Reason)
		}
	}
	if resolver.calls != 0 {
		t.Fatal("oversized materialized headers reached the network")
	}
	request, _ := http.NewRequest("GET", "https://api.example/", nil)
	if _, err = prepareHeaders(request, http.Header{"X-API-Key": {"{{TOKEN}}"}}, token); err != nil || request.Header.Get("X-API-Key") != token {
		t.Fatal("one normal token no longer fits", err)
	}
}
func TestRedactionIsNonrecursiveDeduplicatedAndBounded(t *testing.T) {
	// E appears in the usual mask. Repeated input secrets must never recursively
	// grow that mask or reveal a directly reflected short credential.
	secrets := make([]string, 1000)
	for i := range secrets {
		secrets[i] = "E"
	}
	result, err := newSecretRedactor(secrets).apply(bytes.Repeat([]byte("E"), MaxBodyBytes), MaxBodyBytes)
	if err != nil || len(result) != 0 {
		t.Fatal("short repeated secret expanded during masking", err)
	}
	normal := newSecretRedactor([]string{"long-secret", "Bearer long-secret", "long-secret"})
	result, err = normal.apply([]byte("Bearer long-secret / long-secret"), MaxBodyBytes)
	if err != nil || string(result) != "[REDACTED] / [REDACTED]" {
		t.Fatal("overlapping secret leaked", err)
	}
	_, err = newSecretRedactor([]string{"x"}).apply(bytes.Repeat([]byte("x"), MaxBodyBytes), MaxBodyBytes)
	if !errors.Is(err, errSizeExceeded) {
		t.Fatal("expanded response bypassed size budget", err)
	}
	empty, err := normal.apply(nil, MaxBodyBytes)
	if err != nil || empty == nil {
		t.Fatal("empty HTTP response must remain an encoded byte string")
	}
}
