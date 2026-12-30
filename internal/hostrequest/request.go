// Package hostrequest bounds and traces calls to repository hosts.
package hostrequest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

const (
	Timeout   = 15 * time.Second
	firstRead = 8 * time.Second
)

// Prepare can decline a retry or attach a fresh trace for this attempt.
type Prepare func(ctx context.Context, retry bool) (context.Context, error)

// Do includes reading the response in the overall deadline. Host and operation
// are fixed labels. Neither the request nor errors are safe to log.
func Do[T any](client *http.Client, req *http.Request, host, operation string, readOnly bool, prepare Prepare, handle func(*http.Response, error) (T, error)) (result T, err error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(req.Context(), Timeout)
	defer cancel()

	if req.Body != nil && req.GetBody == nil {
		readOnly = false // No way to replay this body.
	}
	var failed *trace
	var attempts int
	var transient bool
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		attempt := ctx
		if prepare != nil {
			attempt, err = prepare(ctx, attempts > 0)
			if err != nil {
				var zero T
				result = zero
				break
			}
		}
		attempts++
		stop := func() {}
		var headers *time.Timer
		if readOnly && attempts == 1 {
			attempt, stop = context.WithCancel(attempt)
			headers = time.AfterFunc(firstRead, stop)
		}
		tr := &trace{phase: "connect", connection: "new"}
		request := req.WithContext(httptrace.WithClientTrace(attempt, tr.hooks()))
		if attempts > 1 && req.Body != nil {
			request.Body, err = req.GetBody()
			if err != nil {
				stop()
				break
			}
		}
		response, sendErr := client.Do(request)
		// Only the wait for headers borrows from the next attempt. A slow
		// body keeps the original budget once the server has answered.
		headersExpired := headers != nil && !headers.Stop()
		var body responseBody
		if response != nil {
			tr.mark("body")
			tr.status = response.StatusCode
			body.ReadCloser = response.Body
			response.Body = &body
		}
		result, err = handle(response, sendErr)
		// If headers raced the timer, the body read may see the cancellation.
		if headersExpired && ctx.Err() == nil && errors.Is(err, context.Canceled) {
			err = context.DeadlineExceeded
		}
		if response != nil {
			response.Body.Close()
		}
		stop()
		if err == nil {
			break
		}
		failed = tr
		transient = retryable(response, err, body.broken)
		if !readOnly || attempts == 3 || ctx.Err() != nil || !transient {
			break
		}
		// A slow first attempt leaves the entire remainder to one last try.
		if time.Since(started) >= firstRead {
			if attempts == 1 {
				continue
			}
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(50*time.Millisecond + rand.N(100*time.Millisecond)):
		}
	}
	if failed != nil && ctx.Err() != context.Canceled && (attempts > 1 || transient || errors.Is(err, context.DeadlineExceeded)) {
		failed.log(ctx, host, operation, attempts, time.Since(started), err)
	}
	return result, err
}

// An interrupted HTTP/2 stream need not return a net.Error. Observe the
// transport read directly so invalid JSON alone never triggers a retry.
type responseBody struct {
	io.ReadCloser
	broken bool
}

func (b *responseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.broken = true
	}
	return n, err
}

func retryable(response *http.Response, err error, brokenBody bool) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if response == nil {
		return true // Transport failure before headers.
	}
	if response.Header.Get("Retry-After") != "" || response.Header.Get("X-RateLimit-Remaining") == "0" {
		return false
	}
	switch response.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	case http.StatusOK:
		return brokenBody
	}
	return false
}

// Trace hooks can run concurrently, including after a request returns.
type trace struct {
	status            int
	mu                sync.Mutex
	phase, connection string
}

func (tr *trace) mark(phase string) {
	tr.mu.Lock()
	tr.phase = phase
	tr.mu.Unlock()
}

func (tr *trace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { tr.mark("dns") },
		ConnectStart:      func(string, string) { tr.mark("connect") },
		TLSHandshakeStart: func() { tr.mark("tls") },
		GotConn: func(info httptrace.GotConnInfo) {
			tr.mu.Lock()
			tr.phase = "write"
			if info.Reused {
				tr.connection = "reused"
			} else {
				tr.connection = "new"
			}
			tr.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				tr.mark("first_byte")
			}
		},
	}
}

// Report the last failure even when the next attempt succeeded.
func (tr *trace) log(ctx context.Context, host, operation string, attempts int, duration time.Duration, err error) {
	level, outcome := slog.LevelWarn, "failed"
	if err == nil {
		level, outcome = slog.LevelInfo, "recovered"
	}
	tr.mu.Lock()
	phase, connection := tr.phase, tr.connection
	tr.mu.Unlock()
	slog.Log(ctx, level, "Repository host request", "event", "host_request", "repository_host", host,
		"operation", operation, "outcome", outcome, "phase", phase, "connection", connection,
		"attempts", attempts, "failure_status", tr.status, "duration_ms", duration.Milliseconds())
}
