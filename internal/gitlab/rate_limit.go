package gitlab

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

var ErrRateLimited = fmt.Errorf("GitLab %w", mergerequest.ErrRateLimited)

type RateLimitError struct {
	RetryAt time.Time
}

func (*RateLimitError) Error() string { return ErrRateLimited.Error() }
func (*RateLimitError) Unwrap() error { return ErrRateLimited }

func (e *RateLimitError) RetryAfter(now time.Time) time.Duration {
	return max(0, e.RetryAt.Sub(now))
}

func parseRetryAt(value string, now time.Time) time.Time {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		delay := time.Duration(min(seconds, math.MaxInt64/uint64(time.Second))) * time.Second
		return now.Add(max(time.Second, delay))
	}
	if date, err := http.ParseTime(value); err == nil {
		return maxTime(now.Add(time.Second), date)
	}
	return now.Add(5 * time.Second)
}

// One Client serves this installation's GitLab repository reads. During a
// cooldown it returns the upstream deadline without dispatching. The first
// read after the deadline checks whether the account can resume.
type repositoryCooldown struct {
	mu      sync.Mutex
	retryAt time.Time
	probing bool
}

func (g *repositoryCooldown) admit(now time.Time) (probing bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case now.Before(g.retryAt):
		return false, &RateLimitError{RetryAt: g.retryAt}
	case g.probing:
		return false, &RateLimitError{RetryAt: now.Add(time.Second)}
	case !g.retryAt.IsZero():
		g.probing = true
		return true, nil
	default:
		return false, nil
	}
}

func (g *repositoryCooldown) finish(probe bool, err error, status int, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var limited *RateLimitError
	if errors.As(err, &limited) {
		g.retryAt = maxTime(g.retryAt, limited.RetryAt)
	}
	if probe {
		g.probing = false
		if !g.retryAt.After(now) {
			g.retryAt = time.Time{}
			if status == 0 {
				// A canceled or failed connection supplied no recovery evidence.
				g.retryAt = now.Add(time.Second)
			}
		}
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
