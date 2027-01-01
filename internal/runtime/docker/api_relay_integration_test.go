//go:build dockerintegration

package docker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type relayConnectionRepository struct {
	apiconnections.Repository
	mu         sync.Mutex
	connection apiconnections.Connection
}

func (r *relayConnectionRepository) APIConnection(_ context.Context, id string) (apiconnections.Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id != r.connection.ID {
		return apiconnections.Connection{}, apiconnections.ErrNotFound
	}
	return r.connection, nil
}

func (r *relayConnectionRepository) UpdateAPIConnectionCAS(_ context.Context, c apiconnections.Connection, revision int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connection.ID != c.ID || r.connection.Revision != revision {
		return apiconnections.ErrConflict
	}
	r.connection = c
	return nil
}

type relayDNS struct{ ip netip.Addr }

func (r relayDNS) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{r.ip}, nil
}

func TestAPIConnectionRelayRealDockerManagerLossDoesNotReplayPOST(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	rt, err := Open("api-relay-integration", slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	rt.EnableSharedChannels()
	rt.SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority {
		return appRuntime.ManagerAuthority{Generation: 1, Revision: 1, NotAfter: time.Now().Add(time.Minute)}
	})
	sandbox, err := createProvisionedWorkspace(t, ctx, rt, appRuntime.SandboxSpec{OutputOwnerID: "owner", SessionID: "api-relay-" + time.Now().Format("150405.000000000"), Image: image, AgentRuntime: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_ = rt.Delete(cleanup, sandbox)
	})
	// Verify the mandatory contract and finish startup before reserving relay.
	probe := openAgentEventually(t, ctx, rt, sandbox)
	identity := probe.Identity()
	probe.Close()
	sandbox.RuntimeIncarnation = identity.Incarnation
	if !identity.SupportsCurrentContract() {
		t.Fatal("runtime lacks mandatory API relay contract")
	}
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
	started := make(chan struct{}, 2)
	var effects atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectToken := "upstream-canary"
		if r.URL.Path == "/api/reconnected" {
			expectToken = "replacement-canary"
		}
		if r.Header.Get("Authorization") != "Bearer "+expectToken {
			t.Error("wrong token injected by Manager")
		}
		effects.Add(1)
		started <- struct{}{}
		if r.URL.Path == "/api/hold" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("X-Reflected", expectToken)
		w.WriteHeader(200)
		_, _ = w.Write([]byte("result " + expectToken))
	}))
	server.Listener.Close()
	server.Listener, err = net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	id := "api-" + strings.Repeat("1", 32)
	encrypted, _ := cipher.Seal([]byte("upstream-canary"), []byte("pandbox:api-connection:token:"+id))
	repository := &relayConnectionRepository{connection: apiconnections.Connection{ID: id, Name: "API", BaseURL: "https://example.com:" + port + "/api/", TokenCiphertext: encrypted, Revision: 1}}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	connections := apiconnections.NewService(repository, cipher, logger)
	outbound := &apiconnections.HTTP{Connections: connections, Policy: apiconnections.DestinationPolicy{Resolver: relayDNS{ip}}, TLSConfig: &tls.Config{RootCAs: roots}, Logger: logger, Authority: func() bool { return ctx.Err() == nil }}
	start := func() (appRuntime.AgentBridge, <-chan error) {
		t.Helper()
		bridge, e := rt.OpenAgent(appRuntime.RelayContext(ctx), sandbox)
		if e != nil {
			t.Fatal(e)
		}
		ready := make(chan bool, 1)
		done := make(chan error, 1)
		go func() {
			done <- appRuntime.ServeAPIRelay(ctx, bridge, func(requestCtx context.Context, envelope appRuntime.RelayEnvelope) json.RawMessage {
				var request apiconnections.Request
				_ = json.Unmarshal(envelope.Request, &request)
				response := outbound.Do(requestCtx, apiconnections.RequestIdentity{RequestID: envelope.RequestID, SandboxID: sandbox.SessionID, Incarnation: identity.Incarnation, RelayGeneration: envelope.Generation}, []string{id}, request)
				encoded, _ := json.Marshal(response)
				return encoded
			}, func(event, reason, generation string, pending int) {
				if event == "api_relay_connected" {
					ready <- true
				}
			})
		}()
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return bridge, done
	}
	curl := func(path string) (string, error) {
		result, e := rt.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"curl", "--silent", "--show-error", "--include", "--max-time", "15", "--unix-socket", "/run/pandbox/api.sock", "-X", "POST", "-H", "Authorization: Bearer {{TOKEN}}", "http://" + id + path}, WorkingDir: "/workspace", Timeout: 20 * time.Second})
		if e == nil && result.ExitCode != 0 {
			e = context.DeadlineExceeded
		}
		return string(result.Stdout), e
	}
	bridge, done := start()
	result := make(chan string, 1)
	failure := make(chan error, 1)
	go func() { body, e := curl("/hold"); result <- body; failure <- e }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("upstream did not accept POST")
	}
	_ = bridge.Close()
	body := <-result
	if e := <-failure; e != nil || !strings.Contains(body, "outcome_unknown") {
		t.Fatal("lost POST response did not report uncertainty", e)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("old relay retained pending HTTP")
	}
	next, nextDone := start()
	defer func() { next.Close(); <-nextDone }()
	if effects.Load() != 1 {
		t.Fatal("reconnect replayed POST", effects.Load())
	}
	body, err = curl("/status")
	if err != nil || !strings.Contains(body, "200") || strings.Contains(body, "upstream-canary") || !strings.Contains(body, "[REDACTED]") {
		t.Fatal("new relay failed or reflected secret", err)
	}
	if effects.Load() != 2 {
		t.Fatal("new POST was duplicated", effects.Load())
	}

	disconnected, err := connections.Disconnect(ctx, apiconnections.Browser(), id, 1)
	if err != nil || disconnected.State != apiconnections.Disconnected {
		t.Fatalf("disconnect failed: %v", err)
	}
	body, err = curl("/status")
	if err != nil || !strings.Contains(body, "409") || !strings.Contains(body, "connection_disconnected") || effects.Load() != 2 {
		t.Fatalf("disconnected request reached upstream or lacked a refusal: %v", err)
	}
	reconnected, err := connections.Save(ctx, apiconnections.Browser(), id, apiconnections.Input{
		Name: "API", BaseURL: disconnected.BaseURL, Token: new("replacement-canary"), ExpectedRevision: disconnected.Revision,
	})
	if err != nil || reconnected.ID != id {
		t.Fatalf("reconnect did not keep the Sandbox grant: %v", err)
	}
	body, err = curl("/reconnected")
	if err != nil || !strings.Contains(body, "200") || !strings.Contains(body, "[REDACTED]") ||
		strings.Contains(body, "replacement-canary") || effects.Load() != 3 {
		t.Fatalf("same Sandbox did not use the reconnected key safely: %v", err)
	}

}
