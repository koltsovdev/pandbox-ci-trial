package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

type Readiness interface {
	SetReady(bool)
}

// ServeUntilCanceled serves on an already-bound listener and does not return
// until every HTTP handler has stopped. A shutdown timeout is followed by a
// force-close, so dependencies can be closed safely by the caller afterward.
func ServeUntilCanceled(
	ctx context.Context,
	server *http.Server,
	listener net.Listener,
	readiness Readiness,
	shutdownTimeout time.Duration,
) error {
	if server == nil {
		return errors.New("server is required")
	}
	if listener == nil {
		return errors.New("listener is required")
	}
	if readiness == nil {
		return errors.New("readiness is required")
	}
	if shutdownTimeout <= 0 {
		return errors.New("shutdown timeout must be positive")
	}
	connections := newConnectionTracker(server.ConnState)
	server.ConnState = connections.onState
	handler := server.Handler
	if handler == nil {
		handler = http.DefaultServeMux
	}
	server.Handler = connections.trackHandler(handler)

	serveResult := make(chan error, 1)
	readiness.SetReady(true)
	go func() {
		serveResult <- server.Serve(listener)
	}()

	select {
	case err := <-serveResult:
		readiness.SetReady(false)
		closeErr := server.Close()
		hijackedErr := connections.closeHijacked()
		connections.wait()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		return errors.Join(
			wrapError("serve HTTP", err),
			wrapError("close HTTP server", closeErr),
			wrapError("close hijacked HTTP connections", hijackedErr),
		)
	case <-ctx.Done():
		readiness.SetReady(false)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	shutdownErr := server.Shutdown(shutdownCtx)
	cancel()

	var closeErr error
	if shutdownErr != nil {
		closeErr = server.Close()
	}
	hijackedErr := connections.closeHijacked()
	serveErr := <-serveResult
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	connections.wait()

	return errors.Join(
		wrapError("shutdown HTTP server", shutdownErr),
		wrapError("force-close HTTP server", closeErr),
		wrapError("close hijacked HTTP connections", hijackedErr),
		wrapError("serve HTTP during shutdown", serveErr),
	)
}

type connectionTracker struct {
	mu       sync.Mutex
	zero     *sync.Cond
	states   map[net.Conn]http.ConnState
	previous func(net.Conn, http.ConnState)
	handlers int
}

func newConnectionTracker(previous func(net.Conn, http.ConnState)) *connectionTracker {
	tracker := &connectionTracker{
		states:   make(map[net.Conn]http.ConnState),
		previous: previous,
	}
	tracker.zero = sync.NewCond(&tracker.mu)
	return tracker
}

func (t *connectionTracker) onState(connection net.Conn, state http.ConnState) {
	t.mu.Lock()
	switch state {
	case http.StateClosed:
		delete(t.states, connection)
		t.zero.Broadcast()
	default:
		t.states[connection] = state
	}
	t.mu.Unlock()
	if t.previous != nil {
		t.previous(connection, state)
	}
}

func (t *connectionTracker) closeHijacked() error {
	t.mu.Lock()
	hijacked := make([]net.Conn, 0)
	for connection, state := range t.states {
		if state == http.StateHijacked {
			hijacked = append(hijacked, connection)
			delete(t.states, connection)
		}
	}
	if len(hijacked) > 0 {
		t.zero.Broadcast()
	}
	t.mu.Unlock()

	var errs []error
	for _, connection := range hijacked {
		if err := connection.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (t *connectionTracker) trackHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.mu.Lock()
		t.handlers++
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			t.handlers--
			t.zero.Broadcast()
			t.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

func (t *connectionTracker) wait() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.states) > 0 || t.handlers > 0 {
		t.zero.Wait()
	}
}

func wrapError(message string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", message, err)
}
