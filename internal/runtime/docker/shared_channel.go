package docker

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	// sharedOpenTimeout bounds establishing one physical sandbox transport.
	sharedOpenTimeout = 10 * time.Second
	// sharedLossRetry is the pause after an established transport is lost.
	sharedLossRetry = time.Second
	// sharedMaxBackoff caps the jittered retry after failed opens.
	sharedMaxBackoff = time.Minute
	// sharedBackoffDoublings bounds the exponent of that retry.
	sharedBackoffDoublings = 6
)

type sharedPhysicalKey struct{}

// sharedChannel is one sandbox's physical transport slot. ready closes once
// an open attempt settles; later fields change only under Runtime.sharedMu.
type sharedChannel struct {
	ready    chan struct{}
	mux      *appRuntime.Multiplexer
	err      error
	retryAt  time.Time
	attempts int
}

// EnableSharedChannels installs the production sandbox transport owner.
func (r *Runtime) EnableSharedChannels() {
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	if r.sharedCtx != nil {
		return
	}
	r.sharedCtx, r.sharedCancel = context.WithCancel(r.mutationCtx)
	r.shared = map[string]*sharedChannel{}
}
func (r *Runtime) SetRecoveryNotifier(notify func(string)) {
	r.sharedMu.Lock()
	r.onRecovery = notify
	r.sharedMu.Unlock()
}
func (r *Runtime) requestRecovery(id string) {
	r.sharedMu.Lock()
	f := r.onRecovery
	r.sharedMu.Unlock()
	if f != nil {
		f(id)
	}
}

func (r *Runtime) startSharedLocked(key string, expected appRuntime.Sandbox, attempts int) *sharedChannel {
	entry := &sharedChannel{ready: make(chan struct{}), attempts: attempts}
	r.shared[key] = entry
	r.sharedWG.Add(1)
	go func() {
		defer r.sharedWG.Done()
		mux, err := r.openPhysical(expected)
		r.sharedMu.Lock()
		entry.settleLocked(mux, err, attempts)
		r.sharedMu.Unlock()
	}()
	return entry
}

// openPhysical opens the dedicated bridge that a Multiplexer will own; its
// loss asks the session owner for recovery. The transport is the
// sandbox's, not its first caller's: it is opened without that caller's
// incarnation pin, with every other ownership and contract check. Each
// logical attachment checks its own pin (muxIdentityMatches), so a caller
// pinned to an earlier incarnation is refused alone, and its refusal is
// never cached as the sandbox's failure for a caller that expects the
// current runtime.
func (r *Runtime) openPhysical(expected appRuntime.Sandbox) (*appRuntime.Multiplexer, error) {
	expected.RuntimeIncarnation = ""
	opening, cancel := context.WithTimeout(r.sharedCtx, sharedOpenTimeout)
	bridge, err := r.openAgent(context.WithValue(opening, sharedPhysicalKey{}, true), expected)
	cancel()
	if err != nil {
		return nil, err
	}
	return appRuntime.NewMultiplexer(r.sharedCtx, bridge, func() { r.requestRecovery(expected.SessionID) }), nil
}

// forgetSharedFailure drops a failed open cached for the container once it
// is known to run again (a retained start, or one found running): the next
// open tries the started runtime at once instead of answering with a
// failure from before the start. An established transport or an open in
// progress stays as it is.
func (r *Runtime) forgetSharedFailure(containerID string) {
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	entry := r.shared[containerID]
	if entry == nil {
		return
	}
	select {
	case <-entry.ready:
	default:
		return
	}
	if entry.err != nil && entry.mux == nil {
		delete(r.shared, containerID)
	}
}

func (e *sharedChannel) settleLocked(mux *appRuntime.Multiplexer, err error, attempts int) {
	e.err = err
	e.mux = mux
	e.attempts = 0
	if err != nil {
		e.attempts = attempts + 1
	}
	e.retryAt = time.Now().Add(sharedRetryDelay(attempts))
	close(e.ready)
}

func sharedRetryDelay(attempts int) time.Duration {
	backoff := min(time.Duration(1<<min(attempts, sharedBackoffDoublings))*time.Second, sharedMaxBackoff)
	return time.Duration(float64(backoff) * (0.8 + rand.Float64()*0.2))
}

// observeLossLocked turns a transport that ended after it was established into
// a retryable failure of this slot.
func (e *sharedChannel) observeLossLocked() {
	if e.mux == nil {
		return
	}
	select {
	case <-e.mux.Done():
		e.err = e.mux.Err()
		e.mux = nil
		e.retryAt = time.Now().Add(sharedLossRetry)
	default:
	}
}

func (r *Runtime) closeSharedChannels() {
	r.sharedMu.Lock()
	if r.sharedCancel != nil {
		r.sharedCancel()
	}
	r.sharedMu.Unlock()
	r.sharedWG.Wait()
	r.sharedMu.Lock()
	all := make([]*appRuntime.Multiplexer, 0, len(r.shared))
	for _, e := range r.shared {
		if e.mux != nil {
			all = append(all, e.mux)
		}
	}
	r.sharedMu.Unlock()
	var group sync.WaitGroup
	for _, m := range all {
		group.Go(func() { _ = m.Close() })
	}
	group.Wait()
}
