package telegram

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

type updateClient interface {
	updates(context.Context, int64, int, int) ([]update, error)
}

// Telegram can choose a new starting update ID after a week without updates.
// Stop asking for the old range a day before that can happen.
const (
	updateOffsetIdleLimit = 6 * 24 * time.Hour
	updateBatchSize       = 100
	unsettledPollInterval = 250 * time.Millisecond
)

type pendingUpdate struct {
	id      int64
	settled atomic.Bool
}

// Telegram acknowledges updates below the requested offset. Poll from the
// oldest retained update on start and advance only across completed work.
func poll(ctx context.Context, api updateClient, ready func(), handle func(update)) error {
	var offset int64
	lastUpdate := time.Now()
	connected := false
	pending := make([]*pendingUpdate, 0, updateBatchSize)
	wake := make(chan struct{}, 1)
	for ctx.Err() == nil {
		for len(pending) != 0 && pending[0].settled.Load() {
			offset = pending[0].id + 1
			pending[0] = nil
			pending = pending[1:]
		}
		// Refetching a full page cannot reveal a new update until the head
		// settles. Wait for room work without acknowledging any of the page.
		if len(pending) == updateBatchSize {
			select {
			case <-wake:
			case <-ctx.Done():
			}
			continue
		}
		if len(pending) == 0 && time.Since(lastUpdate) >= updateOffsetIdleLimit {
			offset = 0
		}
		timeout := pollTimeoutSeconds
		if !connected {
			timeout = 0
		}
		updates, err := api.updates(ctx, offset, updateBatchSize, timeout)
		if err != nil {
			var refusal apiRefusal
			if errors.As(err, &refusal) && (refusal.code == http.StatusUnauthorized || refusal.code == http.StatusNotFound || refusal.code == http.StatusConflict || refusal.code == http.StatusForbidden) {
				return err
			}
			delay := time.Second
			var rate delivery.RateLimited
			if errors.As(err, &rate) {
				delay = max(delay, rate.RetryAfter)
			}
			if !wait(ctx, delay) {
				return ctx.Err()
			}
			continue
		}
		if !connected {
			connected = true
			ready()
		}
		slices.SortFunc(updates, func(a, b update) int { return cmp.Compare(a.ID, b.ID) })
		next := offset
		if len(pending) != 0 {
			next = pending[len(pending)-1].id + 1
		}
		added := false
		for _, event := range updates {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if event.ID <= 0 || event.ID < next {
				continue
			}
			if len(pending) == updateBatchSize {
				break
			}
			update := &pendingUpdate{id: event.ID}
			event.settled = func() {
				update.settled.Store(true)
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			pending = append(pending, update)
			next = event.ID + 1
			added = true
			lastUpdate = time.Now()
			handle(event)
		}
		if len(pending) != 0 && !added {
			// getUpdates can return the same unconfirmed page immediately.
			// Check for new updates, including later items of a pending album,
			// without spinning while an earlier room is still working.
			timer := time.NewTimer(unsettledPollInterval)
			select {
			case <-ctx.Done():
			case <-wake:
			case <-timer.C:
			}
			timer.Stop()
		}
	}
	return ctx.Err()
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
