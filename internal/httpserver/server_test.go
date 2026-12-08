package httpserver

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

type readinessRecorder struct {
	mu     sync.Mutex
	values []bool
}

func (r *readinessRecorder) SetReady(ready bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values = append(r.values, ready)
}

func (r *readinessRecorder) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.values...)
}

func TestServeUntilCanceledDrainsAndTracksReadiness(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readiness := &readinessRecorder{}
	result := make(chan error, 1)
	go func() {
		result <- ServeUntilCanceled(ctx, &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})}, listener, readiness, time.Second)
	}()

	waitForReadiness(t, readiness, true)
	response, err := http.Get("http://" + listener.Addr().String())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}

	cancel()
	if err := <-result; err != nil {
		t.Fatalf("ServeUntilCanceled() error = %v", err)
	}
	if got := readiness.snapshot(); len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("readiness transitions = %v, want [true false]", got)
	}
}

func TestServeUntilCanceledForceClosesAfterTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	requestStarted := make(chan struct{})
	var startedOnce sync.Once
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(requestStarted) })
		<-r.Context().Done()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	readiness := &readinessRecorder{}
	result := make(chan error, 1)
	go func() {
		result <- ServeUntilCanceled(ctx, server, listener, readiness, 20*time.Millisecond)
	}()
	waitForReadiness(t, readiness, true)

	requestResult := make(chan error, 1)
	go func() {
		response, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		requestResult <- err
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("request did not reach handler")
	}

	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ServeUntilCanceled() error = %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ServeUntilCanceled did not force-close the server")
	}
	select {
	case <-requestResult:
	case <-time.After(time.Second):
		t.Fatal("client request remained blocked after force-close")
	}
}

func TestServeUntilCanceledClosesHijackedConnections(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	hijacked := make(chan net.Conn, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		connection, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("Hijack() error = %v", err)
			return
		}
		if err := buffer.Flush(); err != nil {
			t.Errorf("flush hijacked connection: %v", err)
		}
		hijacked <- connection
	})}
	ctx, cancel := context.WithCancel(context.Background())
	readiness := &readinessRecorder{}
	result := make(chan error, 1)
	go func() {
		result <- ServeUntilCanceled(ctx, server, listener, readiness, time.Second)
	}()
	waitForReadiness(t, readiness, true)

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: pandbox\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case connection := <-hijacked:
		if connection == nil {
			t.Fatal("hijacked connection is nil")
		}
	case <-time.After(time.Second):
		t.Fatal("connection was not hijacked")
	}

	cancel()
	if err := <-result; err != nil {
		t.Fatalf("ServeUntilCanceled() error = %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	if _, err := bufio.NewReader(client).ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after shutdown error = %v, want EOF", err)
	}
}

func waitForReadiness(t *testing.T, readiness *readinessRecorder, want bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		values := readiness.snapshot()
		if len(values) > 0 && values[len(values)-1] == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("readiness never became %t: %v", want, readiness.snapshot())
}
