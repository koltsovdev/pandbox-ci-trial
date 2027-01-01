package apiconnections

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// Bind a real private interface so tests exercise the production destination
// policy (including pinned dialing and TLS hostname verification) unmodified.
func privateUpstream(t *testing.T, handler http.HandlerFunc) (string, *tls.Config, *fixedResolver) {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var ip netip.Addr
	for _, address := range addresses {
		prefix, e := netip.ParsePrefix(address.String())
		if e == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
			ip = prefix.Addr()
			break
		}
	}
	if !ip.IsValid() {
		t.Fatal("private network interface is required for destination policy tests")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = listener
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return "https://example.com:" + port + "/api/", &tls.Config{RootCAs: roots}, &fixedResolver{ips: []netip.Addr{ip}}
}
func TestHTTPAuthorizationResponseAndPrivacy(t *testing.T) {
	for _, mode := range []string{"bearer", "custom", "basic"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := fixtureService(t)
			var logs bytes.Buffer
			token := "secret-canary-1235-$()-{{TOKEN}}"
			var observedHost string
			base, tlsConfig, resolver := privateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				observedHost = r.Host
				if r.URL.Path != "/api/search" || r.URL.Query().Get("page") != "2" {
					t.Error("wrong destination")
				}
				if r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Real-IP") != "" || r.Header.Get("X-Original-URL") != "" {
					t.Error("forwarding or cookie header retained")
				}
				auth := r.Header.Get("Authorization")
				switch mode {
				case "bearer":
					if auth != "Bearer "+token {
						t.Error("bearer not substituted")
					}
				case "custom":
					auth = r.Header.Get("X-API-Key")
					if auth != token {
						t.Error("custom header not substituted")
					}
				case "basic":
					u, p, ok := r.BasicAuth()
					if !ok || u != token || p != "token" {
						t.Error("Basic not substituted")
					}
				}
				w.Header().Set("X-Reflected", token+auth)
				w.Header().Set("X-Pandbox-Error", "upstream-spoof")
				w.Header().Set("Set-Cookie", "private=value")
				w.Header().Set("ETag", "old")
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(429)
				writer := gzip.NewWriter(w)
				_, _ = fmt.Fprint(writer, "response ", token, auth)
				_ = writer.Close()
			})
			c := savedConnection(t, s, base)
			headers := http.Header{"Authorization": {"Bearer {{TOKEN}}"}, "Cookie": {"session=value"}, "X-Forwarded-Host": {"evil"}, "X-Real-IP": {"127.0.0.1"}, "X-Original-URL": {"/admin"}}
			if mode == "custom" {
				headers.Del("Authorization")
				headers.Set("X-API-Key", "{{TOKEN}}")
			}
			if mode == "basic" {
				headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("{{TOKEN}}:token")))
			}
			h := HTTP{Connections: s, Policy: DestinationPolicy{Resolver: resolver}, Logger: slog.New(slog.NewJSONHandler(&logs, nil)), TLSConfig: tlsConfig, Authority: func() bool { return true }}
			response := h.Do(t.Context(), RequestIdentity{RequestID: "request", SandboxID: "sandbox", Incarnation: "runtime", RelayGeneration: "generation"}, []string{c.ID}, Request{ConnectionID: c.ID, Method: "POST", Target: "/search?page=2", Headers: headers, Body: []byte("query")})
			if response.Status != 429 || response.Outcome != "upstream_response" {
				t.Fatalf("unexpected response: status=%d reason=%s", response.Status, response.Reason)
			}
			if !strings.HasPrefix(observedHost, "example.com:") {
				t.Fatal("incoming host used upstream")
			}
			encoded, _ := json.Marshal(response)
			for _, canary := range []string{token, base64.StdEncoding.EncodeToString([]byte(token + ":token"))} {
				if bytes.Contains(encoded, []byte(canary)) || bytes.Contains(logs.Bytes(), []byte(canary)) {
					t.Fatal("secret reflected")
				}
			}
			for _, key := range []string{"X-Pandbox-Error", "Set-Cookie", "ETag", "Content-Encoding", "Content-Length"} {
				if response.Headers.Get(key) != "" {
					t.Errorf("unsafe response header %s", key)
				}
			}
			for _, event := range []string{"api_request_started", "api_request_dispatching", "api_request_finished"} {
				if !strings.Contains(logs.String(), event) {
					t.Error("missing diagnostic", event)
				}
			}
			if resolver.calls != 1 {
				t.Fatal("destination resolved more than once", resolver.calls)
			}
		})
	}
}
func TestHTTPFailuresStayBoundedAndDoNotDispatch(t *testing.T) {
	s, store := fixtureService(t)
	calls := 0
	base, tlsConfig, resolver := privateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/redirect":
			w.Header().Set("Location", "https://other.invalid/")
			w.WriteHeader(302)
		case "/api/encoding":
			w.Header().Set("Content-Encoding", "br")
		case "/api/large":
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			_, _ = z.Write(bytes.Repeat([]byte{'a'}, MaxBodyBytes+1))
			_ = z.Close()
		default:
			w.WriteHeader(401)
		}
	})
	c := savedConnection(t, s, base)
	h := HTTP{Connections: s, Policy: DestinationPolicy{Resolver: resolver}, TLSConfig: tlsConfig, Logger: s.logger, Authority: func() bool { return true }}
	identity := RequestIdentity{RequestID: "request"}
	request := Request{ConnectionID: c.ID, Method: "GET", Target: "/status", Headers: http.Header{"Authorization": {"Bearer {{TOKEN}}"}}}
	invalid := []Request{request, request, request, request, request}
	invalid[0].Target = "//evil.example"
	invalid[1].Headers = http.Header{"Authorization": {"Bearer {{TOKEN}}", "other"}}
	invalid[2].Headers = http.Header{"Host": {"{{TOKEN}}"}}
	invalid[3].Headers = http.Header{"X-Key": {"bad\r\nheader"}}
	invalid[4].Headers = http.Header{"Authorization": {"Basic invalid"}}
	for _, input := range invalid {
		result := h.Do(t.Context(), identity, []string{c.ID}, input)
		if result.Status != 400 || result.Outcome != "not_dispatched" {
			t.Fatal("invalid request accepted", result.Status, result.Reason)
		}
	}
	denied := h.Do(t.Context(), identity, nil, request)
	if denied.Status != 403 || calls != 0 {
		t.Fatal("access denial dispatched")
	}
	for _, entry := range []struct {
		path   string
		status int
		reason string
	}{{"/redirect", 302, ""}, {"/status", 401, ""}, {"/encoding", 502, "unsupported_response_encoding"}, {"/large", 502, "response_too_large"}} {
		request.Target = entry.path
		response := h.Do(t.Context(), identity, []string{c.ID}, request)
		if response.Status != entry.status || response.Reason != entry.reason {
			t.Fatalf("%s: %d %s", entry.path, response.Status, response.Reason)
		}
	}
	if calls != 4 {
		t.Fatal("redirect followed or business request retried", calls)
	}
	h.Authority = func() bool { return false }
	response := h.Do(t.Context(), identity, []string{c.ID}, request)
	if response.Reason != "authority_lost" || calls != 4 {
		t.Fatal("stale Manager dispatched")
	}
	_ = store.DeleteAPIConnectionCAS(t.Context(), c.ID, 1)
	response = h.Do(t.Context(), identity, []string{c.ID}, request)
	if response.Reason != "connection_deleted" || calls != 4 {
		t.Fatal("deleted connection dispatched")
	}
}

func TestGraylogShapedBasicPaginationFitsMeasuredBodyBudget(t *testing.T) {
	service, _ := fixtureService(t)
	token := "secret-canary-1235-$()-{{TOKEN}}"
	base, tlsConfig, resolver := privateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != token || password != "token" {
			t.Error("Basic API authorization failed")
		}
		size := 100
		if r.URL.Query().Get("large") == "1" {
			size = 1000
		}
		messages := make([]map[string]any, size)
		for i := range messages {
			messages[i] = map[string]any{"index": "events_0", "message": map[string]any{"_id": fmt.Sprintf("event-%d", i), "timestamp": "2026-10-30T12:00:00Z", "source": "api-fixture", "service": "pandbox-v1", "level": 6, "message": strings.Repeat("Synthetic log event. ", 50)}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"total_results": 1000, "messages": messages})
	})
	c := savedConnection(t, service, base)
	h := HTTP{Connections: service, Policy: DestinationPolicy{Resolver: resolver}, TLSConfig: tlsConfig, Logger: service.logger, Authority: func() bool { return true }}
	total := 0
	for page := range 10 {
		response := h.Do(t.Context(), RequestIdentity{RequestID: fmt.Sprintf("page-%d", page)}, []string{c.ID}, Request{ConnectionID: c.ID, Method: "GET", Target: fmt.Sprintf("/search/universal/relative?query=service:pandbox-v1&range=900&limit=100&offset=%d", page*100), Headers: http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("{{TOKEN}}:token"))}}})
		if response.Status != 200 {
			t.Fatal("useful page rejected", response.Reason)
		}
		var data struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(response.Body, &data); err != nil {
			t.Fatal(err)
		}
		total += len(data.Messages)
		if page == 0 {
			t.Logf("synthetic Graylog-shaped page: messages=100 decompressed_bytes=%d body_limit=%d", len(response.Body), MaxBodyBytes)
		}
	}
	if total != 1000 {
		t.Fatal("pagination lost messages")
	}
	oversized := h.Do(t.Context(), RequestIdentity{RequestID: "oversized"}, []string{c.ID}, Request{ConnectionID: c.ID, Method: "GET", Target: "/search?large=1", Headers: http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("{{TOKEN}}:token"))}}})
	if oversized.Reason != "response_too_large" {
		t.Fatal("oversized unpaginated response accepted")
	}
}

func TestHTTPDisconnectRefusesAndReconnectRestoresTheSameSandboxGrant(t *testing.T) {
	s, store := fixtureService(t)
	const former, replacement = "former-key-canary", "replacement-key-canary"
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	s.logger = logger
	base, tlsConfig, resolver := privateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+replacement {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, "ok ", replacement)
	})
	input := Input{Name: "API", BaseURL: base, Documentation: "Documentation", Token: new(former)}
	connected, err := s.Save(t.Context(), Browser(), "", input)
	if err != nil || connected.State != Connected {
		t.Fatalf("create: state %q, %v", connected.State, err)
	}
	id := connected.ID
	identity := RequestIdentity{SandboxID: "same-sandbox", Incarnation: "same-runtime", RelayGeneration: "same-relay"}
	allowed := []string{id}
	request := Request{ConnectionID: id, Method: "GET", Target: "/status", Headers: http.Header{"Authorization": {"Bearer {{TOKEN}}"}}}
	relay := HTTP{Connections: s, Policy: DestinationPolicy{Resolver: resolver}, TLSConfig: tlsConfig, Logger: logger, Authority: func() bool { return true }}

	if result := relay.Do(t.Context(), identity, allowed, request); result.Status != http.StatusUnauthorized {
		t.Fatalf("initial upstream status %d", result.Status)
	}
	all, err := s.List(t.Context())
	if err != nil || len(all) != 1 || all[0].State != ConnectedWithError || all[0].Problem != "upstream_authentication_failed" {
		t.Fatal("upstream rejection did not set the connection health")
	}
	disconnected, err := s.Disconnect(t.Context(), Browser(), id, connected.Revision)
	if err != nil || disconnected.ID != id || disconnected.State != Disconnected || disconnected.TokenConfigured {
		t.Fatalf("disconnect: state %q, %v", disconnected.State, err)
	}
	if raw, err := store.APIConnection(t.Context(), id); err != nil || len(raw.TokenCiphertext) != 0 {
		t.Fatal("the encrypted token remained after disconnect", err)
	}
	if attempt := relay.Do(t.Context(), identity, allowed, request); attempt.Status != http.StatusConflict ||
		attempt.Reason != "connection_disconnected" || attempt.Outcome != "not_dispatched" || resolver.calls != 1 {
		t.Fatalf("disconnected request reached upstream or missed the explicit refusal: %d %s", attempt.Status, attempt.Reason)
	}
	if err := s.ConfirmRevision(t.Context(), id, connected.Revision); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("the last dispatch check accepted the old token: %v", err)
	}

	input.ExpectedRevision, input.Token = disconnected.Revision, new(replacement)
	reconnected, err := s.Save(t.Context(), Browser(), id, input)
	if err != nil || reconnected.ID != id || reconnected.State != Connected || reconnected.Problem != "" {
		t.Fatalf("reconnect: state %q, %v", reconnected.State, err)
	}
	result := relay.Do(t.Context(), identity, allowed, request)
	if result.Status != http.StatusOK || resolver.calls != 2 || string(result.Body) != "ok [REDACTED]" {
		t.Fatalf("same Sandbox could not relay with the replacement token: %d (%s)", result.Status, result.Reason)
	}
	for _, canary := range []string{former, replacement} {
		if strings.Contains(logs.String(), canary) || strings.Contains(string(result.Body), canary) {
			t.Fatal("a relay observation exposed credential material")
		}
	}
}
