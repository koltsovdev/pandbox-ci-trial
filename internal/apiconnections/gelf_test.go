package apiconnections_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

func TestEntireProductionGELFAndVisibleResponseExcludeCanary(t *testing.T) {
	events := make(chan []byte, 8)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		events <- data
		w.WriteHeader(202)
	}))
	defer collector.Close()
	var local bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Component: "manager", Transport: "http", Endpoint: collector.URL + "/gelf", OutboxDir: filepath.Join(t.TempDir(), "outbox")}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	token := "secret-canary-1235-$()-{{TOKEN}}"
	addresses, _ := net.InterfaceAddrs()
	var ip netip.Addr
	for _, address := range addresses {
		prefix, e := netip.ParsePrefix(address.String())
		if e == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
			ip = prefix.Addr()
			break
		}
	}
	if !ip.IsValid() {
		t.Fatal("private test interface required")
	}
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Reflected", token+r.Header.Get("Authorization"))
		w.WriteHeader(403)
		_, _ = w.Write([]byte(token + r.Header.Get("Authorization")))
	}))
	upstream.Listener.Close()
	upstream.Listener, err = net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	upstream.StartTLS()
	defer upstream.Close()
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	_, port, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	tlsConfig := &tls.Config{RootCAs: roots}
	resolver := gelfResolver{ip: ip}
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	id := "api-" + strings.Repeat("1", 32)
	encrypted, _ := cipher.Seal([]byte(token), []byte("pandbox:api-connection:token:"+id))
	connection := apiconnections.Connection{ID: id, BaseURL: "https://example.com:" + port + "/api/", TokenCiphertext: encrypted, Revision: 1}
	service := apiconnections.NewService(gelfRepository{connection: connection}, cipher, logger)
	outbound := apiconnections.HTTP{Connections: service, Logger: logger, Policy: apiconnections.DestinationPolicy{Resolver: resolver}, TLSConfig: tlsConfig, Authority: func() bool { return true }}
	result := outbound.Do(t.Context(), apiconnections.RequestIdentity{RequestID: "gelf-request", SandboxID: "sandbox", Incarnation: "incarnation", RelayGeneration: "generation"}, []string{connection.ID}, apiconnections.Request{ConnectionID: connection.ID, Method: "GET", Target: "/private?query=not-logged", Headers: http.Header{"Authorization": {"Bearer {{TOKEN}}"}}})
	visible, _ := json.Marshal(result)
	if bytes.Contains(visible, []byte(token)) || bytes.Contains(local.Bytes(), []byte(token)) {
		t.Fatal("canary in response or local log")
	}
	found := map[string]bool{}
	for len(found) < 3 {
		select {
		case raw := <-events:
			if bytes.Contains(raw, []byte(token)) || bytes.Contains(raw, []byte("not-logged")) || bytes.Contains(raw, []byte("Authorization")) {
				t.Fatal("secret or content in entire GELF event")
			}
			var event map[string]any
			if err = json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			if event["_request_id"] != "gelf-request" {
				t.Fatal("GELF lost correlation")
			}
			name, _ := event["_event"].(string)
			found[name] = true
		case <-time.After(3 * time.Second):
			t.Fatal("missing production GELF events")
		}
	}
	for _, name := range []string{"api_request_started", "api_request_dispatching", "api_request_finished"} {
		if !found[name] {
			t.Fatal("missing event", name)
		}
	}
}

type gelfRepository struct {
	apiconnections.Repository
	connection apiconnections.Connection
}

func (r gelfRepository) APIConnection(context.Context, string) (apiconnections.Connection, error) {
	return r.connection, nil
}

type gelfResolver struct{ ip netip.Addr }

func (r gelfResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{r.ip}, nil
}
