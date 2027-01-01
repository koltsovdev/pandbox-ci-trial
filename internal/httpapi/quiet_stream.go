package httpapi

import (
	"context"
	"net/http"
	"time"
)

// quietStream keeps an event stream alive while it has nothing to send, and
// checks a browser's session again. openEventStream checks a device.
type quietStream struct {
	keepalive *time.Ticker
	recheck   *time.Ticker // nil for a device
	write     func(string) error
	allowed   func() bool
}

func (a authAPI) newQuietStream(r *http.Request, mobile bool, write func(string) error) *quietStream {
	q := &quietStream{keepalive: time.NewTicker(eventKeepalive), write: write, allowed: func() bool { return a.streamAuthorized(r) }}
	if !mobile {
		q.recheck = time.NewTicker(eventRevalidation)
	}
	return q
}

func (q *quietStream) stop() {
	q.keepalive.Stop()
	if q.recheck != nil {
		q.recheck.Stop()
	}
}

// awaitSignal returns false when the stream must end.
func awaitSignal[T any](ctx context.Context, q *quietStream, signal <-chan T) (T, bool) {
	var none T
	var recheck <-chan time.Time
	if q.recheck != nil {
		recheck = q.recheck.C
	}
	for {
		select {
		case <-ctx.Done():
			return none, false
		case value := <-signal:
			return value, true
		case <-q.keepalive.C:
			if q.write(": keepalive\n\n") != nil {
				return none, false
			}
		case <-recheck:
			if !q.allowed() {
				return none, false
			}
		}
	}
}
