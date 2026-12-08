package telegram

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	wizardRefreshInterval = 5 * time.Second
	wizardIdleTimeout     = 2 * time.Minute
)

func (r *room) stopWizardObserver() {
	if card := r.wizardCard; card != nil && card.stopObserving != nil {
		card.stopObserving()
		card.stopObserving = nil
	}
}

func (w *worker) updateWizardObserver(r *room) {
	card := r.wizardCard
	if card == nil || card.id == 0 || card.observerFailed || r.wizard == nil || r.wizard.refresh == nil {
		r.stopWizardObserver()
		return
	}
	if card.stopObserving != nil {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, wizardIdleTimeout)
	if w.launch(func() { w.observeWizard(ctx, r, card) }) {
		card.stopObserving = cancel
	} else {
		cancel()
	}
}

func (w *worker) observeWizard(ctx context.Context, r *room, card *wizardCard) {
	ticker := time.NewTicker(wizardRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !w.refreshObservedWizard(ctx, r, card) {
				return
			}
		}
	}
}

func (w *worker) refreshObservedWizard(parent context.Context, r *room, card *wizardCard) bool {
	if !r.mu.TryLock() {
		return true
	}
	view := r.wizard
	active := parent.Err() == nil && r.wizardCard == card && card.id != 0 && view != nil && view.refresh != nil
	held := card.retryAt.After(time.Now())
	r.mu.Unlock()
	if !active {
		return false
	}
	if held {
		return true
	}

	read, cancel := context.WithTimeout(parent, 15*time.Second)
	next := view.refresh(read)
	cancel()
	if parent.Err() != nil || !r.mu.TryLock() {
		return parent.Err() == nil
	}
	defer r.mu.Unlock()
	// Catalog reads cannot overwrite a click, a new wizard, or a link.
	if r.wizard != view || r.wizardCard != card || card.id == 0 {
		return true
	}
	next.fit()
	if r.menu != nil && card.text == view.text && sameWizardView(*view, next) {
		return true
	}

	ctx, stop := context.WithTimeout(parent, wizardRefreshInterval-time.Second)
	defer stop()
	menu, keyboard := newWizardMenu(next)
	err := w.patchControlCard(ctx, r, card, Link{}, "", next.text, keyboard, w.writeWizardObservation)
	switch {
	case err == nil:
		r.wizard = &next
		r.menu = nil
		installWizardMenu(r, menu)
		card.retryAt = time.Time{}
	case errors.Is(err, errUnconfirmed):
		r.menu = nil
	default:
		var rate delivery.RateLimited
		var refusal apiRefusal
		var moved chatMigrated
		if errors.As(err, &rate) {
			card.retryAt = time.Now().Add(max(time.Second, rate.RetryAfter))
		} else if errors.As(err, &refusal) || errors.As(err, &moved) ||
			errors.Is(err, errAccessDenied) || errors.Is(err, delivery.ErrLinkChanged) {
			card.observerFailed = true
			if card.id == 0 {
				r.menu = nil
			}
			r.stopWizardObserver()
			return false
		}
	}
	return true
}

// A background edit never waits out a provider retry under the room lock.
func (w *worker) writeWizardObservation(ctx context.Context, r *room, authorize, send func(context.Context) error) error {
	err := r.pacer.Attempt(ctx, func(context.Context) error { return nil }, func(ctx context.Context) error {
		return w.botPacer.Attempt(ctx, authorize, send)
	})
	return w.observeChatMigration(r.id, err)
}

func sameWizardView(a, b wizardView) bool {
	return a.text == b.text && a.key == b.key && a.styleSelected == b.styleSelected && slices.EqualFunc(a.rows, b.rows, func(left, right []choice) bool {
		return slices.EqualFunc(left, right, func(x, y choice) bool { return x.label == y.label })
	})
}
