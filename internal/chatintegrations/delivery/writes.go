package delivery

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	rateRetryMin = 500 * time.Millisecond
	rateRetryMax = 4 * time.Second
)

// RateLimited is a definite refusal to dispatch an outbound request. Only
// providers with evidence of a shared limit should set AccountWide.
type RateLimited struct {
	RetryAfter  time.Duration
	AccountWide bool
}

func (RateLimited) Error() string { return "chat provider rate limited the write" }

// Pacer spaces actual outbound write attempts across readers of one
// integration. A per-reader delay does not reserve a slot.
type Pacer struct {
	mu           sync.Mutex
	turn         chan struct{}
	next         time.Time
	blockedUntil time.Time
	interval     time.Duration
	logger       *slog.Logger
	now          func() time.Time
	wait         func(context.Context, time.Duration) error
}

func NewPacer(interval time.Duration, logger *slog.Logger) *Pacer {
	return &Pacer{turn: make(chan struct{}, 1), interval: interval, logger: logger, now: time.Now, wait: sleep}
}

// Write calls before just before each attempted write, including after a
// wait. The caller supplies any deadline required by the provider's
// idempotency window. Only classified rate limits are retried here.
func (p *Pacer) Write(ctx context.Context, before, send func(context.Context) error) error {
	return p.retryRateLimits(ctx, func() error { return p.Attempt(ctx, before, send) })
}

// PreparedWrite owns the bounded resources for one dispatch attempt.
// Release runs after the attempt or error and before a provider retry delay.
type PreparedWrite struct {
	// Authorize runs once the pacing turn is ready. It must be cheap and
	// bounded, and must not perform preparation or retry I/O.
	Authorize func(context.Context) error
	Send      func() error
	Release   func()
}

// WritePrepared does I/O before joining the queue of ready writes. A ready
// write keeps its buffer for ordinary pacing, so competing text cannot force
// another read. Account-wide limits and Retry-After release the buffer.
func (p *Pacer) WritePrepared(ctx context.Context, prepare func(context.Context) (PreparedWrite, error)) error {
	return p.retryRateLimits(ctx, func() error {
		return p.AttemptPrepared(ctx, prepare)
	})
}

// AttemptPrepared dispatches a prepared request once. The caller handles
// provider retry and backoff after releasing any prepared resources.
func (p *Pacer) AttemptPrepared(ctx context.Context, prepare func(context.Context) (PreparedWrite, error)) error {
	for {
		if err := p.waitUntil(ctx, p.availableAt()); err != nil {
			return err
		}
		sent, err := p.tryPrepared(ctx, prepare)
		if sent || err != nil {
			return err
		}
	}
}

func (p *Pacer) tryPrepared(ctx context.Context, prepare func(context.Context) (PreparedWrite, error)) (bool, error) {
	write, err := prepare(ctx)
	if write.Release != nil {
		defer write.Release()
	}
	if err != nil {
		return false, err
	}
	if taken, err := p.takeReadyTurn(ctx, write.Authorize); !taken || err != nil {
		return false, err
	}
	return true, write.Send()
}

func (p *Pacer) takeReadyTurn(ctx context.Context, authorize func(context.Context) error) (bool, error) {
	if err := p.waitTurn(ctx); err != nil {
		return false, err
	}
	defer func() { <-p.turn }()

	p.mu.Lock()
	next, blockedUntil := p.next, p.blockedUntil
	p.mu.Unlock()
	if blockedUntil.After(p.now()) {
		return false, nil
	}
	// Only the local dispatch cadence can hold this turn. The take also
	// checks for an account-wide limit learned by an in-flight request.
	if err := p.waitUntil(ctx, next); err != nil {
		return false, err
	}
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return false, err
		}
	}
	return p.take(ctx)
}

func (p *Pacer) waitTurn(ctx context.Context) error {
	select {
	case p.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pacer) retryRateLimits(ctx context.Context, attempt func() error) error {
	for backoff := rateRetryMin; ; backoff = min(2*backoff, rateRetryMax) {
		err := attempt()
		var rate RateLimited
		if !errors.As(err, &rate) {
			return err
		}
		retryAt := p.now().Add(max(backoff, rate.RetryAfter))
		if rate.AccountWide {
			p.deferAccount(retryAt)
		}
		if p.logger != nil {
			p.logger.Info("chat provider deferred a write", "reason", "rate_limited", "retry_at", retryAt, "account_wide", rate.AccountWide)
		}
		if err := p.waitUntil(ctx, retryAt); err != nil {
			return err
		}
	}
}

// Attempt paces a single write, for best-effort notices that cannot hold a
// reader for another provider retry.
func (p *Pacer) Attempt(ctx context.Context, before, send func(context.Context) error) error {
	if err := p.acquire(ctx, before); err != nil {
		return err
	}
	return send(ctx)
}

func (p *Pacer) acquire(ctx context.Context, before func(context.Context) error) error {
	for {
		if err := p.waitUntil(ctx, p.availableAt()); err != nil {
			return err
		}
		if err := before(ctx); err != nil {
			return err
		}
		if acquired, err := p.takeReadyTurn(ctx, nil); acquired || err != nil {
			return err
		}
	}
}

func (p *Pacer) availableAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return latest(p.next, p.blockedUntil)
}

func (p *Pacer) take(ctx context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := p.now()
	if p.next.After(now) || p.blockedUntil.After(now) {
		return false, nil
	}
	p.next = now.Add(p.interval)
	return true, nil
}

func (p *Pacer) deferAccount(until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blockedUntil = latest(until, p.blockedUntil)
}

func (p *Pacer) waitUntil(ctx context.Context, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !at.Before(deadline) {
		return context.DeadlineExceeded
	}
	if delay := at.Sub(p.now()); delay > 0 {
		return p.wait(ctx, delay)
	}
	return nil
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
