package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/storage"
)

// sandboxLimitsEvery spaces the reads of the sandbox limits for the live
// readings: with a shared pool each one asks Docker up to three times.
const sandboxLimitsEvery = time.Minute

// readingsFrame is one event for a stream. Failed ends the stream.
type readingsFrame struct {
	data   []byte
	failed bool
}

// latestReadings reads the live numbers once for all open streams, and only
// while there is one. It reads after statisticsFeed told of a change, so it
// has no period of its own; a reading equal to the last one tells nobody.
type latestReadings struct {
	feed   *statisticsFeed
	limits WorkspaceLimitsService // nil without the service
	wake   chan struct{}

	mu        sync.Mutex
	listeners map[chan readingsFrame]struct{}
	last      []byte // nil while nobody listens and after a failed read

	// Only run uses the fields below.
	shownLimits     *mobileview.SandboxLimits
	limitsReadAt    time.Time
	storageVersion  storage.StatisticsVersion
	storageRevision uint64
}

func newLatestReadings(ctx context.Context, feed *statisticsFeed, limits WorkspaceLimitsService) *latestReadings {
	latest := &latestReadings{feed: feed, limits: limits, wake: make(chan struct{}, 1), listeners: map[chan readingsFrame]struct{}{}}
	go latest.run(ctx)
	return latest
}

// watch gives the last reading at once or, without one, asks for it.
func (l *latestReadings) watch() (<-chan readingsFrame, func()) {
	frames := make(chan readingsFrame, 1)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listeners[frames] = struct{}{}
	if len(l.listeners) == 1 {
		l.feed.watch(l.wake, true)
	}
	if l.last != nil {
		frames <- readingsFrame{data: l.last}
	} else {
		wakeStatistics(l.wake)
	}
	return frames, func() { l.leave(frames) }
}

func (l *latestReadings) leave(frames chan readingsFrame) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.listeners, frames)
	if len(l.listeners) == 0 {
		// Nobody is told of changes from now on, so this reading ages.
		l.last = nil
		l.feed.watch(l.wake, false)
	}
}

func (l *latestReadings) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		}
		if !l.watched() {
			continue
		}
		data, err := l.read(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Error("Live resource readings failed", "event", "resource_readings", "outcome", "failed", "error", err)
		}
		l.publish(data, err != nil)
	}
}

func (l *latestReadings) watched() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.listeners) > 0
}

func (l *latestReadings) publish(data []byte, failed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.listeners) == 0 || !failed && bytes.Equal(l.last, data) {
		return
	}
	l.last = data
	for frames := range l.listeners {
		// A slow stream gets the newest reading, not each one.
		select {
		case <-frames:
		default:
		}
		frames <- readingsFrame{data: data, failed: failed}
	}
}

func (l *latestReadings) read(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, statisticsReadBudget)
	defer cancel()
	limits := make(chan struct{})
	go func() { defer close(limits); l.readLimits(ctx) }()
	latest, err := l.feed.source.Readings(ctx, auth.OwnerID)
	if err != nil {
		cancel()
		<-limits
		return nil, err
	}
	l.readStorageVersion(ctx)
	<-limits
	return json.Marshal(mobileview.FromReadings(latest, l.shownLimits, l.storageRevision))
}

// readLimits keeps the limits for a minute, a failed read too: then there
// are none to show. A read that read canceled is as if it never was: the
// answer may also be a pool that only looks blocked, without an error.
func (l *latestReadings) readLimits(ctx context.Context) {
	if l.limits == nil || !l.limitsReadAt.IsZero() && time.Since(l.limitsReadAt) < sandboxLimitsEvery {
		return
	}
	started := time.Now()
	state, err := l.limits.WorkspaceLimits(ctx)
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	l.limitsReadAt, l.shownLimits = started, nil
	if err != nil {
		slog.Warn("Sandbox limits are left out of the live readings", "event", "resource_readings", "outcome", "partial", "error", err)
		return
	}
	limits := mobileview.FromSandboxLimits(state)
	l.shownLimits = &limits
}

// readStorageVersion gives the disk breakdown a number that changes with it.
// After a failed read the number stays, and the next reading checks again.
func (l *latestReadings) readStorageVersion(ctx context.Context) {
	if l.feed.storage == nil {
		return
	}
	version, err := l.feed.storage.StatisticsVersion(ctx)
	if err != nil {
		slog.Warn("The state of the disk breakdown could not be read", "event", "resource_readings", "outcome", "partial", "error", err)
		return
	}
	if l.storageRevision == 0 || version != l.storageVersion {
		l.storageVersion = version
		l.storageRevision++
	}
}
