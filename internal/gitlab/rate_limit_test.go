package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryAfterSupportsSecondsAndHTTPDate(t *testing.T) {
	now := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"37": 37 * time.Second, now.Add(55 * time.Second).Format(http.TimeFormat): 55 * time.Second,
		"": 5 * time.Second, "invalid": 5 * time.Second, "0": time.Second,
	} {
		if got := parseRetryAt(value, now).Sub(now); got != want {
			t.Errorf("Retry-After %q = %s, want %s", value, got, want)
		}
	}
	if got := parseRetryAt("999999999999999999999", now).Sub(now); got < 10*time.Minute {
		t.Fatalf("large delay wrapped to %s", got)
	}
}

func TestRepositoryCooldownSuppressesAcrossOperationsAndProbesOnce(t *testing.T) {
	var calls atomic.Int32
	probeStarted, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			close(probeStarted)
			select {
			case <-release:
				_, _ = fmt.Fprint(w, "[]")
			case <-r.Context().Done():
			}
		default:
			_, _ = fmt.Fprint(w, "[]")
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, fixedToken("secret"))
	client.http = server.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err := client.Project(ctx, "owner", 42)
	var limited *RateLimitError
	if !errors.As(err, &limited) || !errors.Is(err, ErrRateLimited) || limited.RetryAfter(time.Now()) < 59*time.Second {
		t.Fatalf("upstream 429 = %v, typed deadline %+v", err, limited)
	}
	_, _, err = client.SearchProjects(ctx, "another-owner", "", 1, 20)
	var deferred *RateLimitError
	if !errors.As(err, &deferred) || !deferred.RetryAt.Equal(limited.RetryAt) || calls.Load() != 1 {
		t.Fatalf("cross-operation cooldown = %v, requests = %d", err, calls.Load())
	}

	client.cooldown.mu.Lock()
	client.cooldown.retryAt = time.Now().Add(-time.Second)
	client.cooldown.mu.Unlock()
	probed := make(chan error, 1)
	go func() {
		_, _, err := client.SearchProjects(ctx, "owner", "probe", 1, 20)
		probed <- err
	}()
	select {
	case <-probeStarted:
	case <-ctx.Done():
		t.Fatal("the recovery probe did not reach GitLab")
	}
	_, _, err = client.SearchProjects(ctx, "owner", "concurrent", 1, 20)
	close(release)
	if !errors.Is(err, ErrRateLimited) || calls.Load() != 2 {
		t.Fatalf("concurrent read during recovery = %v, requests = %d", err, calls.Load())
	}
	if err := <-probed; err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.SearchProjects(ctx, "owner", "after-probe", 1, 20); err != nil || calls.Load() != 3 {
		t.Fatalf("after recovery = %v, requests = %d", err, calls.Load())
	}
}

func TestCooldownKeepsRecoverySingleAfterAnUnconfirmedProbe(t *testing.T) {
	now := time.Now()
	gate := repositoryCooldown{retryAt: now}
	probe, err := gate.admit(now)
	if err != nil || !probe {
		t.Fatalf("first recovery probe = %t, %v", probe, err)
	}
	gate.finish(probe, context.Canceled, 0, now)
	if _, err := gate.admit(now); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("unconfirmed recovery let traffic through: %v", err)
	}
	if probe, err := gate.admit(now.Add(time.Second)); err != nil || !probe {
		t.Fatalf("second recovery probe = %t, %v", probe, err)
	}
}
