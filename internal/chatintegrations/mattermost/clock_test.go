package mattermost

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
)

func withVirtualTime(test func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) { synctest.Test(t, test) }
}

// A socket blocked in Accept or Read would prevent synctest from advancing
// time. Use pipes so HTTP still handles framing, short bodies and cancellation.
func pipeServer(handler http.Handler) *httptest.Server {
	l := &pipeListener{pending: make(chan net.Conn), closed: make(chan struct{})}
	server := &httptest.Server{Listener: l, Config: &http.Server{Handler: handler}}
	server.Start()
	server.Client().Transport.(*http.Transport).DialContext = l.dial
	return server
}

func pipeClient(server *httptest.Server, token string) client {
	c := newClient(server.URL, token)
	c.http.Transport = server.Client().Transport
	return c
}

type pipeListener struct {
	pending chan net.Conn
	closed  chan struct{}
	once    sync.Once
}

type pipeAddr struct{}

func (pipeAddr) Network() string       { return "pipe" }
func (pipeAddr) String() string        { return "mattermost.invalid:80" }
func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.pending:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) dial(ctx context.Context, _, address string) (net.Conn, error) {
	if address != l.Addr().String() {
		return nil, fmt.Errorf("unexpected Mattermost address %q", address)
	}
	local, remote := net.Pipe()
	select {
	case l.pending <- remote:
		return local, nil
	case <-ctx.Done():
	case <-l.closed:
	}
	local.Close()
	remote.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, net.ErrClosed
}
