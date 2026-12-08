package httpapi

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestAttemptLimiterSeparatesFlowsAndExpiresEntries(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newAttemptLimiter()
	limiter.limit = 2
	limiter.window = time.Minute
	limiter.now = func() time.Time { return now }
	request := httptest.NewRequest("POST", "/", nil)
	request.RemoteAddr = "192.0.2.1:1234"
	if !limiter.Allow(request, "owner", "login") {
		t.Fatal("first login attempt was rejected")
	}
	if !limiter.Allow(request, "owner", "login") {
		t.Fatal("second login attempt was rejected")
	}
	if limiter.Allow(request, "owner", "login") {
		t.Fatal("login limit was not enforced")
	}
	if !limiter.Allow(request, "owner", "setup") {
		t.Fatal("independent setup flow was limited")
	}
	now = now.Add(time.Minute)
	if !limiter.Allow(request, "owner", "login") {
		t.Fatal("expired limit was not reset")
	}
	limiter.Success(request, "owner", "login")
	if !limiter.Allow(request, "owner", "login") {
		t.Fatal("successful authentication did not reset limit")
	}
}
