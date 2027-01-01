package hostrequest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name            string
		caller, elapsed time.Duration
		attempts        int
	}{
		{"shared budget", time.Minute, 15 * time.Second, 2},
		{"short caller", 3 * time.Second, 3 * time.Second, 1},
		{"short remainder", 10 * time.Second, 10 * time.Second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
				started := time.Now()
				calls := 0
				client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 2 && time.Since(started) != 8*time.Second {
						t.Fatalf("retry at %s", time.Since(started))
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})}
				_, err := Do(client, req, "github", "list", true, nil, transportResult)
				if !errors.Is(err, context.DeadlineExceeded) || calls != tc.attempts || time.Since(started) != tc.elapsed {
					t.Fatalf("after %s: calls=%d err=%v", time.Since(started), calls, err)
				}
			})
		})
	}
}

func TestRetrySharesPreflightDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 8 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
		started := time.Now()
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				time.Sleep(time.Second)
				return nil, io.ErrUnexpectedEOF
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		_, err := Do(client, req, "github", "list", true, nil, transportResult)
		if !errors.Is(err, context.DeadlineExceeded) || calls != 2 || time.Since(started) != budget {
			t.Fatalf("after %s: calls=%d err=%v", time.Since(started), calls, err)
		}
	})
}

func transportResult(resp *http.Response, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, errors.New("unexpected status")
	}
	return resp.StatusCode, nil
}

func TestBodyKeepsFullBudgetAfterHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid", nil)
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			reader, writer := io.Pipe()
			go func() {
				select {
				case <-r.Context().Done():
					writer.CloseWithError(r.Context().Err())
				case <-time.After(10 * time.Second):
					_, _ = io.WriteString(writer, "complete")
					writer.Close()
				}
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		})}
		body, err := Do(client, req, "github", "list", true, nil, func(resp *http.Response, err error) ([]byte, error) {
			if err != nil {
				return nil, err
			}
			return io.ReadAll(resp.Body)
		})
		if err != nil || string(body) != "complete" || calls != 1 {
			t.Fatalf("body=%q calls=%d err=%v", body, calls, err)
		}
	})
}

func TestHeadersRaceFirstReadTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid", nil)
		started := time.Now()
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				<-r.Context().Done()
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(r.Context().Err()))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("complete"))}, nil
		})}
		body, err := Do(client, req, "github", "list", true, nil, func(resp *http.Response, err error) ([]byte, error) {
			if err != nil {
				return nil, err
			}
			return io.ReadAll(resp.Body)
		})
		if err != nil || string(body) != "complete" || calls != 2 || time.Since(started) != firstRead {
			t.Fatalf("after %s: body=%q calls=%d err=%v", time.Since(started), body, calls, err)
		}
	})
}

func TestDeclinedRetryLogsFirstFailureOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := captureLog(t)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid", nil)
		limited := errors.New("rate limited")
		prepare := func(ctx context.Context, retry bool) (context.Context, error) {
			if retry {
				return nil, limited
			}
			return ctx, nil
		}
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			httptrace.ContextClientTrace(r.Context()).DNSStart(httptrace.DNSStartInfo{})
			return nil, errors.New("lookup failed")
		})}
		_, err := Do(client, req, "gitlab", "list", true, prepare, transportResult)
		line := log.String()
		if !errors.Is(err, limited) || calls != 1 || strings.Count(line, "\n") != 1 ||
			!strings.Contains(line, "phase=dns") || !strings.Contains(line, "attempts=1") || !strings.Contains(line, "outcome=failed") {
			t.Fatalf("calls=%d err=%v log=%s", calls, err, line)
		}
	})
}

func TestCallerCancellationBeforeHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := captureLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			time.AfterFunc(time.Second, cancel)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		_, err := Do(client, req, "github", "list", true, nil, transportResult)
		if !errors.Is(err, context.Canceled) || calls != 1 || log.Len() != 0 {
			t.Fatalf("calls=%d err=%v log=%s", calls, err, log)
		}
	})
}

func TestOrdinaryRejectionsAreSilent(t *testing.T) {
	log := captureLog(t)
	for _, status := range []int{404, 409, 422} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid", nil)
		client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}
		code, err := Do(client, req, "github", "list", true, nil, transportResult)
		if err == nil || code != status || log.Len() != 0 {
			t.Fatalf("status=%d err=%v log=%s", code, err, log)
		}
	}
}

func TestWritePreservesGetBodyWithoutRetrying(t *testing.T) {
	for _, failure := range []string{"bad gateway", "disconnect after write"} {
		t.Run(failure, func(t *testing.T) {
			const payload = `{"sha":"reviewed"}`
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://example.invalid", strings.NewReader(payload))
			calls := 0
			client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				if r.GetBody == nil {
					t.Fatal("transport lost GetBody")
				}
				copyBody, err := r.GetBody()
				if err != nil {
					t.Fatal(err)
				}
				defer copyBody.Close()
				for _, body := range []io.Reader{r.Body, copyBody} {
					if data, err := io.ReadAll(body); err != nil || string(data) != payload {
						t.Fatalf("body=%q err=%v", data, err)
					}
				}
				httptrace.ContextClientTrace(r.Context()).WroteRequest(httptrace.WroteRequestInfo{})
				if failure == "bad gateway" {
					return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
				}
				return nil, io.ErrUnexpectedEOF
			})}
			_, err := Do(client, req, "github", "merge", false, nil, transportResult)
			if calls != 1 || err == nil {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &log
}

func TestCancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := captureLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			time.AfterFunc(time.Millisecond, cancel)
			return nil, errors.New("connection lost")
		})}
		_, err := Do(client, req, "gitlab", "list", true, nil, transportResult)
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		if log.Len() != 0 {
			t.Fatalf("logged caller cancellation: %s", log)
		}
	})
}

func TestOneSafeLogForThreeAttempts(t *testing.T) {
	for _, succeeds := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			log := captureLog(t)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid/private-project", nil)
			req.Header.Set("Authorization", "private-token")
			calls := 0
			client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if succeeds && calls == 3 {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}
				trace := httptrace.ContextClientTrace(r.Context())
				trace.GotConn(httptrace.GotConnInfo{Reused: true})
				if !succeeds {
					trace.GotConn(httptrace.GotConnInfo{Reused: false})
				}
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				return nil, errors.New("private-error")
			})}
			started := time.Now()
			_, err := Do(client, req, "github", "list", true, nil, transportResult)
			if calls != 3 || (err == nil) != succeeds || time.Since(started) <= 0 || time.Since(started) >= time.Second {
				t.Fatalf("after %s: calls=%d err=%v", time.Since(started), calls, err)
			}
			line := log.String()
			if strings.Count(line, "\n") != 1 || strings.Contains(line, "private") || strings.Contains(line, "example.invalid") {
				t.Fatalf("unexpected log: %s", line)
			}
			outcome, connection := "failed", "new"
			if succeeds {
				outcome, connection = "recovered", "reused"
			}
			for _, field := range []string{"repository_host=github", "operation=list", "connection=" + connection, "phase=first_byte", "attempts=3", "duration_ms=", "outcome=" + outcome} {
				if !strings.Contains(line, field) {
					t.Errorf("missing %s: %s", field, line)
				}
			}
		})
	}
}
