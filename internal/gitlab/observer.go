package gitlab

import (
	"context"
	"sync"
	"time"
)

// RepositoryRequestEvent describes one safe, request-scoped repository call.
// It deliberately contains no URL, query text, headers, token, or response body.
type RepositoryRequestEvent struct {
	Stage     string
	Operation string
	HasSearch bool
	Page      int
	PerPage   int
	Duration  time.Duration
	Outcome   string
	Status    int
	InFlight  int64
	TimeoutAt string
	Reused    bool
	DNS       *time.Duration
	Connect   *time.Duration
	TLS       *time.Duration
	Write     *time.Duration
	FirstByte *time.Duration
	ReadBody  *time.Duration
}

type RepositoryRequestObserver func(RepositoryRequestEvent)
type repositoryObserverKey struct{}

func WithRepositoryRequestObserver(ctx context.Context, observer RepositoryRequestObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, repositoryObserverKey{}, observer)
}

func repositoryObserver(ctx context.Context) RepositoryRequestObserver {
	observer, _ := ctx.Value(repositoryObserverKey{}).(RepositoryRequestObserver)
	return observer
}

type traceTiming struct {
	mu                                                              sync.Mutex
	started                                                         time.Time
	dnsStart, connectStart, tlsStart, wrote, firstByte, bodyStarted time.Time
	dns, connect, tls, write, waitFirstByte, readBody               *time.Duration
	reused                                                          bool
	phase                                                           string
}

func newTraceTiming() *traceTiming {
	return &traceTiming{started: time.Now(), phase: "request_setup"}
}
func durationPtr(value time.Duration) *time.Duration { return &value }
func (t *traceTiming) markPhase(phase string)        { t.mu.Lock(); t.phase = phase; t.mu.Unlock() }
func (t *traceTiming) startBody() {
	t.mu.Lock()
	t.bodyStarted = time.Now()
	t.phase = "read_body"
	t.mu.Unlock()
}
func (t *traceTiming) snapshot() (string, bool, *time.Duration, *time.Duration, *time.Duration, *time.Duration, *time.Duration, *time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.phase, t.reused, t.dns, t.connect, t.tls, t.write, t.waitFirstByte, t.readBody
}
