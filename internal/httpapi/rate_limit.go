package httpapi

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type attemptWindow struct {
	started time.Time
	count   int
}
type attemptLimiter struct {
	mu        sync.Mutex
	attempts  map[string]attemptWindow
	now       func() time.Time
	limit     int
	window    time.Duration
	lastPrune time.Time
}

const maxAttemptLimiterKeys = 4096

func newAttemptLimiter() *attemptLimiter {
	return &attemptLimiter{attempts: map[string]attemptWindow{}, now: time.Now, limit: 5, window: 5 * time.Minute}
}
func (l *attemptLimiter) keys(request *http.Request, owner, scope string) []string {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		host = request.RemoteAddr
	}
	keys := []string{scope + ":ip:" + host}
	if owner = strings.ToLower(strings.TrimSpace(owner)); owner != "" {
		keys = append(keys, scope+":owner:"+owner)
	}
	return keys
}

func (l *attemptLimiter) Allow(request *http.Request, owner, scope string) bool {
	if l == nil {
		return true
	}
	keys := l.keys(request, owner, scope)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastPrune.IsZero() || now.Sub(l.lastPrune) >= l.window {
		for key, entry := range l.attempts {
			if now.Sub(entry.started) >= l.window {
				delete(l.attempts, key)
			}
		}
		l.lastPrune = now
	}
	for _, key := range keys {
		if _, exists := l.attempts[key]; !exists && len(l.attempts) >= maxAttemptLimiterKeys {
			// The IP bucket is first and remains enough to bound an attacker that
			// sends an unbounded sequence of invented usernames.
			continue
		}
		entry := l.attempts[key]
		if !entry.started.IsZero() && now.Sub(entry.started) < l.window && entry.count >= l.limit {
			return false
		}
	}
	for _, key := range keys {
		if _, exists := l.attempts[key]; !exists && len(l.attempts) >= maxAttemptLimiterKeys {
			continue
		}
		entry := l.attempts[key]
		if entry.started.IsZero() || now.Sub(entry.started) >= l.window {
			entry = attemptWindow{started: now}
		}
		entry.count++
		l.attempts[key] = entry
	}
	return true
}

func (l *attemptLimiter) Success(request *http.Request, owner, scope string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range l.keys(request, owner, scope) {
		delete(l.attempts, key)
	}
}
