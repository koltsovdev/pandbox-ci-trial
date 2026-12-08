package telegram

import (
	"context"
	"errors"
	"time"
)

type controlView struct {
	target linkedRoom
	card   wizardCard
	menu   *menu
}

func (w *worker) showControl(ctx context.Context, r *room, view *controlView, authority linkedRoom, text string, choices ...choice) bool {
	view.menu = nil
	rows := make([][]choice, 0, len(choices))
	for _, item := range choices {
		rows = append(rows, []choice{item})
	}
	next, keyboard := newMenu(authority.link, authority.generation, rows)
	card := &view.card
	if card.id != 0 {
		err := w.editControlCard(ctx, r, card, next.link, next.generation, text, keyboard)
		if err != nil && !errors.Is(err, errWizardEditTargetLost) {
			return false
		}
	}
	if card.id == 0 && (card.postUnconfirmed || !w.sendControlCard(ctx, r, card, text, next, keyboard)) {
		return false
	}
	if len(next.choices) != 0 {
		next.messageID, next.threadID = card.id, card.threadID
		next.expires = time.Now().Add(20 * time.Minute)
		view.menu = next
	}
	return true
}

func (r *room) findMenu(message message) (*menu, func() bool) {
	matches := func(candidate *menu) bool {
		return candidate != nil && candidate.messageID == message.ID && candidate.threadID == message.ThreadID
	}
	for _, slot := range []**menu{&r.menu, &r.form.menu, &r.closing.menu} {
		if matches(*slot) {
			return *slot, func() bool {
				*slot = nil
				return true
			}
		}
	}
	return nil, nil
}
