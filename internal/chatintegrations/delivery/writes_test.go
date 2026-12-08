package delivery

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type pacerClock struct {
	mu      sync.Mutex
	current time.Time
}

func (c *pacerClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *pacerClock) wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(delay)
	return nil
}

func allowWrite(context.Context) error { return nil }

func TestPacerRechecksLinkAfterLongRateLimit(t *testing.T) {
	clock := &pacerClock{current: time.Now()}
	pacer := NewPacer(time.Second/5, nil)
	pacer.now, pacer.wait = clock.now, clock.wait
	start := clock.now()
	attempts := 0
	authorize := func(context.Context) error {
		if !clock.now().Before(start.Add(2 * time.Minute)) {
			return ErrLinkChanged
		}
		return nil
	}
	err := pacer.Write(t.Context(), authorize, func(context.Context) error {
		attempts++
		return RateLimited{RetryAfter: 2 * time.Minute}
	})
	if !errors.Is(err, ErrLinkChanged) || attempts != 1 || clock.now().Sub(start) != 2*time.Minute {
		t.Fatalf("attempts=%d, delay=%s, error=%v", attempts, clock.now().Sub(start), err)
	}
}

func TestPacerUsesAccountSlotsOnlyForActualWrites(t *testing.T) {
	clock := &pacerClock{current: time.Now()}
	p := NewPacer(time.Second/5, nil)
	p.now = clock.now
	start := clock.now()
	deferred := make(chan struct{})
	release := make(chan struct{})
	p.wait = func(ctx context.Context, delay time.Duration) error {
		if delay == 90*time.Second {
			close(deferred)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return clock.wait(ctx, delay)
	}
	first := make(chan []time.Duration, 1)
	result := make(chan error, 1)
	go func() {
		var attempts []time.Duration
		err := p.Write(t.Context(), allowWrite, func(context.Context) error {
			attempts = append(attempts, clock.now().Sub(start))
			if len(attempts) == 1 {
				return RateLimited{RetryAfter: 90 * time.Second}
			}
			return nil
		})
		first <- attempts
		result <- err
	}()
	select {
	case <-deferred:
	case <-time.After(time.Second):
		t.Fatal("provider deferral did not start")
	}
	for _, due := range []time.Duration{200 * time.Millisecond, 400 * time.Millisecond} {
		if err := p.Write(t.Context(), allowWrite, func(context.Context) error {
			if elapsed := clock.now().Sub(start); elapsed != due {
				t.Errorf("concurrent room wrote at %v, want %v", elapsed, due)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got := <-first; len(got) != 2 || got[0] != 0 || got[1] < 90*time.Second {
		t.Fatalf("deferred writes=%v", got)
	}
}

func TestPacerRespectsKnownAccountLimitAndAttemptDeadline(t *testing.T) {
	clock := &pacerClock{current: time.Now()}
	p := NewPacer(time.Second/5, nil)
	p.now, p.wait = clock.now, clock.wait
	start := clock.now()
	ctx, cancel := context.WithDeadline(t.Context(), start.Add(25*time.Second))
	defer cancel()
	calls := 0
	err := p.Write(ctx, allowWrite, func(context.Context) error {
		calls++
		return RateLimited{RetryAfter: 90 * time.Second, AccountWide: true}
	})
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 || clock.now() != start {
		t.Fatalf("calls=%d, delay=%s, error=%v", calls, clock.now().Sub(start), err)
	}
	if err := p.Write(t.Context(), allowWrite, func(context.Context) error {
		if elapsed := clock.now().Sub(start); elapsed != 90*time.Second {
			t.Errorf("other reader wrote at %v, want account delay", elapsed)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPacerBacksOffRateLimitsButNeverRetriesAnUnclassifiedWrite(t *testing.T) {
	clock := &pacerClock{current: time.Now()}
	p := NewPacer(time.Second/5, nil)
	p.now, p.wait = clock.now, clock.wait
	start := clock.now()
	disconnected := errors.New("transport interrupted")
	var times []time.Duration
	err := p.Write(t.Context(), allowWrite, func(context.Context) error {
		times = append(times, clock.now().Sub(start))
		if len(times) <= 3 {
			return RateLimited{}
		}
		return disconnected
	})
	want := []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond, 3500 * time.Millisecond}
	if !errors.Is(err, disconnected) || !reflect.DeepEqual(times, want) {
		t.Fatalf("attempts=%v, error=%v", times, err)
	}
}

func TestPacerReleasesPreparedResourcesBeforeAnyWait(t *testing.T) {
	clock := &pacerClock{current: time.Now()}
	p := NewPacer(200*time.Millisecond, nil)
	p.now = clock.now
	start := clock.now()
	prepares, held, releases := 0, 0, 0
	var writes []time.Duration
	p.wait = func(ctx context.Context, delay time.Duration) error {
		if held != 0 {
			t.Fatalf("pacing waited %v while a prepared write still held resources", delay)
		}
		return clock.wait(ctx, delay)
	}
	err := p.WritePrepared(t.Context(), func(ctx context.Context) (PreparedWrite, error) {
		prepares++
		held++
		if prepares == 1 {
			// An already-dispatched request discovers an account-wide limit.
			p.deferAccount(clock.now().Add(200 * time.Millisecond))
		}
		return PreparedWrite{
			Send: func() error {
				writes = append(writes, clock.now().Sub(start))
				if len(writes) == 1 {
					return RateLimited{RetryAfter: time.Minute}
				}
				return nil
			},
			Release: func() {
				held--
				releases++
			},
		}, nil
	})
	want := []time.Duration{200 * time.Millisecond, time.Minute + 200*time.Millisecond}
	if err != nil || !reflect.DeepEqual(writes, want) || prepares != 3 || releases != 3 || held != 0 {
		t.Fatalf("writes=%v want=%v prepares=%d releases=%d held=%d err=%v", writes, want, prepares, releases, held, err)
	}
}

func TestPacerPreparedWriteMakesProgressUnderContinuousTextWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		p := NewPacer(200*time.Millisecond, nil)
		startText := make(chan struct{})
		textReady := make(chan struct{})
		textSent := make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-startText:
			case <-ctx.Done():
				return
			}
			var ready sync.Once
			for ctx.Err() == nil {
				_ = p.Write(ctx, func(context.Context) error {
					ready.Do(func() { close(textReady) })
					return nil
				}, func(context.Context) error {
					select {
					case textSent <- struct{}{}:
					default:
					}
					return nil
				})
			}
		}()

		prepares := 0
		err := p.WritePrepared(ctx, func(context.Context) (PreparedWrite, error) {
			prepares++
			if prepares == 1 {
				close(startText)
				<-textReady
				// The competing writer has reached the pacing turn and
				// keeps trying to write between file preparations.
				synctest.Wait()
			}
			return PreparedWrite{Send: func() error { return nil }}, nil
		})
		if err != nil || prepares != 1 {
			t.Fatalf("busy text writer displaced the prepared upload: prepares=%d, err=%v", prepares, err)
		}
		<-textSent
		cancel()
		<-done
	})
}
