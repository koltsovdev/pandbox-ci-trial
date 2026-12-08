//go:build e2e

package httpapi

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"
)

// The proxy changes only the selected real DELETE response. Inventory, inspect,
// provisioning and hijacked runtime bridges still reach the owned real Engine.
type deleteOverlapProxy struct {
	target        atomic.Value
	phase         atomic.Int32
	deletes       atomic.Int32
	applied       chan struct{}
	release       chan struct{}
	signalApplied sync.Once
	signalRelease sync.Once
	transport     *http.Transport
	forward       *httputil.ReverseProxy
}

func newDeleteOverlapProxy(t *testing.T) (*deleteOverlapProxy, string) {
	t.Helper()
	engine, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	dial := engine.Dialer()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	t.Cleanup(transport.CloseIdleConnections)
	proxy := &deleteOverlapProxy{applied: make(chan struct{}), release: make(chan struct{}), transport: transport}
	proxy.target.Store("")
	proxy.forward = &httputil.ReverseProxy{Director: func(request *http.Request) {
		request.URL.Scheme = "http"
		request.URL.Host = "docker"
		request.Host = "docker"
	}, Transport: transport}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	t.Cleanup(proxy.releaseACK)
	return proxy, "tcp://" + strings.TrimPrefix(server.URL, "http://")
}

func (p *deleteOverlapProxy) releaseACK() { p.signalRelease.Do(func() { close(p.release) }) }

func (p *deleteOverlapProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target := p.target.Load().(string)
	if target == "" || r.Method != http.MethodDelete || !strings.HasSuffix(r.URL.Path, "/containers/"+target) {
		p.forward.ServeHTTP(w, r)
		return
	}
	p.deletes.Add(1)
	if p.phase.Load() == 1 {
		p.refuse(w)
		return
	}
	if p.applyRemoval(w, r) {
		p.loseACK(w, r)
	}
}

func (p *deleteOverlapProxy) refuse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	// A transient Engine refusal retries within the normal bounded backoff.
	// Conflicts intentionally retain the cleanup obligation for a minute.
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, `{"message":"PRIVATE_DELETE_CANARY temporarily unavailable"}`)
}

func (p *deleteOverlapProxy) applyRemoval(w http.ResponseWriter, r *http.Request) bool {
	request := r.Clone(r.Context())
	request.URL.Scheme = "http"
	request.URL.Host = "docker"
	request.Host = "docker"
	request.RequestURI = ""
	response, err := p.transport.RoundTrip(request)
	if err != nil {
		http.Error(w, "owned DELETE transport unavailable", http.StatusBadGateway)
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		w.WriteHeader(response.StatusCode)
		return false
	}
	return true
}

func (p *deleteOverlapProxy) loseACK(w http.ResponseWriter, r *http.Request) {
	// Removal has committed. Hold its acknowledgement while the real Collector
	// samples the healthy neighbor, then lose the response at the socket boundary.
	p.signalApplied.Do(func() { close(p.applied) })
	select {
	case <-p.release:
	case <-r.Context().Done():
	}
	connection, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = connection.Close()
	}
}
