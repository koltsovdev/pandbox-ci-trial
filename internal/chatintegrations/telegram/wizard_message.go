package telegram

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// The room lock serializes updates to the exact wizard message. Wizard
// drafts, callback tokens and the target all belong to the current worker.
type wizardCard struct {
	id              int64
	threadID        int64
	text            string
	postUnconfirmed bool
	stopObserving   context.CancelFunc
	observerFailed  bool
	retryAt         time.Time
}

func (w *worker) showWizardLoading(ctx context.Context, r *room, label string) {
	if r.wizardCard == nil || r.wizardCard.id == 0 {
		return
	}
	// A slow cosmetic edit must leave time for the already-accepted action.
	pending, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	keyboard := &inlineKeyboard{Buttons: [][]inlineButton{{{Text: label, Disabled: &struct{}{}}}}}
	err := w.editWizard(pending, r, Link{}, "", "Loading…", keyboard)
	var refusal apiRefusal
	if errors.As(err, &refusal) && refusal.code == http.StatusBadRequest && !errors.Is(err, errWizardEditTargetLost) {
		// Older Bot API versions don't recognize disabled inline buttons.
		_ = w.editWizard(pending, r, Link{}, "", "Loading…", &inlineKeyboard{Buttons: [][]inlineButton{}})
	}
}

func (w *worker) publishWizard(ctx context.Context, r *room, text string, next *menu, keyboard *inlineKeyboard) bool {
	card := r.wizardCard
	r.menu = nil
	if card.id != 0 {
		err := w.editControlCard(ctx, r, card, next.link, next.generation, text, keyboard)
		if err == nil {
			installWizardMenu(r, next)
			return true
		}
		if !errors.Is(err, errWizardEditTargetLost) {
			return false
		}
	}
	if card.postUnconfirmed || !w.sendControlCard(ctx, r, card, text, next, keyboard) {
		return false
	}
	installWizardMenu(r, next)
	return true
}

func installWizardMenu(r *room, next *menu) {
	if len(next.choices) != 0 {
		next.messageID, next.threadID = r.wizardCard.id, r.wizardCard.threadID
		r.menu = next
	}
}

func (w *worker) sendControlCard(ctx context.Context, r *room, card *wizardCard, text string, next *menu, keyboard *inlineKeyboard) bool {
	err := w.write(ctx, r, func(ctx context.Context) error {
		return w.guard(ctx, r, next.link, next.generation)
	}, func(ctx context.Context) error {
		posted, err := w.client.send(ctx, sendMessage{ChatID: r.id, ThreadID: card.threadID, Text: text, Keyboard: keyboard})
		if err != nil {
			card.postUnconfirmed = errors.Is(err, errUnconfirmed)
			return err
		}
		card.id, card.threadID, card.text = posted.ID, posted.ThreadID, text
		return nil
	})
	return err == nil
}

func (w *worker) editWizard(ctx context.Context, r *room, link Link, generation, text string, keyboard *inlineKeyboard) error {
	return w.editControlCard(ctx, r, r.wizardCard, link, generation, text, keyboard)
}

func (w *worker) editControlCard(ctx context.Context, r *room, card *wizardCard, link Link, generation, text string, keyboard *inlineKeyboard) error {
	return w.patchControlCard(ctx, r, card, link, generation, text, keyboard, w.write)
}

type controlWriter func(context.Context, *room, func(context.Context) error, func(context.Context) error) error

func (w *worker) patchControlCard(ctx context.Context, r *room, card *wizardCard, link Link, generation, text string, keyboard *inlineKeyboard, write controlWriter) error {
	edit := editMessage{ChatID: r.id, MessageID: card.id, Keyboard: keyboard}
	if card.text != text {
		edit.Text = text
	}
	err := write(ctx, r, func(ctx context.Context) error {
		return w.guard(ctx, r, link, generation)
	}, func(ctx context.Context) error {
		return w.client.edit(ctx, edit)
	})
	switch {
	case err == nil:
		card.text = text
	case errors.Is(err, errWizardEditTargetLost):
		card.id, card.text = 0, ""
	case errors.Is(err, errUnconfirmed):
		// The write may already have changed the text. The next attempt
		// must send the full body to the same ID.
		card.text = ""
	}
	return err
}
