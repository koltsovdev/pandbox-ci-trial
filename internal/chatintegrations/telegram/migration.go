package telegram

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

func (w *worker) handleMigrationMessage(m message, settled func()) bool {
	if m.MigrateToChatID == 0 && m.MigrateFromChatID == 0 {
		return false
	}
	var scheduled bool
	if w.afterBinding(m.Date) {
		switch {
		case m.Chat.Type == chatGroup && m.MigrateFromChatID == 0:
			scheduled = w.scheduleChatMigration(m.Chat.ID, m.MigrateToChatID, m.Chat.ID, settled)
		case m.Chat.Type == chatSupergroup && m.MigrateToChatID == 0:
			scheduled = w.scheduleChatMigration(m.MigrateFromChatID, m.Chat.ID, m.Chat.ID, settled)
		}
	}
	if !scheduled && settled != nil {
		settled()
	}
	return true
}

func (w *worker) observeChatMigration(chatID int64, err error) error {
	var migrated chatMigrated
	if errors.As(err, &migrated) {
		w.scheduleChatMigration(chatID, migrated.to, chatID, nil)
	}
	return err
}

func (w *worker) scheduleChatMigration(from, to, inbox int64, settled func()) bool {
	if from >= 0 || to >= 0 || from == to || w.bound.Load() <= 0 || w.ctx.Err() != nil {
		return false
	}
	r := w.room(from)
	// The new chat's service message also orders the move before subsequent
	// input from that chat, even if the old chat already reported the move.
	if r.migrationTo.CompareAndSwap(0, to) || (inbox == to && r.migrationTo.Load() == to) {
		w.enqueueUpdate(w.room(inbox), roomUpdate{settled: settled, action: func() { w.moveChatLink(from, to) }})
		return true
	}
	return false
}

func (w *worker) pendingChatMigration(chatID int64) error {
	if value, ok := w.rooms.Load(chatID); ok {
		if to := value.(*room).migrationTo.Load(); to != 0 {
			return chatMigrated{to: to}
		}
	}
	return nil
}

func (w *worker) moveChatLink(from, to int64) {
	old, next := w.room(from), w.room(to)
	first, second := old, next
	if from > to {
		first, second = next, old
	}
	first.mu.Lock()
	second.mu.Lock()
	reason := w.moveChatLinkLocked(old, next)
	announce := reason != "" && old.migrationNotice != reason
	old.migrationNotice = reason
	second.mu.Unlock()
	first.mu.Unlock()
	if owner := w.bound.Load(); announce && owner > 0 {
		w.inputNotice(w.room(owner), "The Telegram group was upgraded. "+reason+" Input from the old group is blocked.")
	}
}

func (w *worker) moveChatLinkLocked(old, next *room) string {
	ctx, cancel := context.WithTimeout(w.ctx, roomActionTimeout)
	defer cancel()
	link, err := w.link(ctx, old)
	if err != nil {
		return "Pandbox could not look up the old group’s room."
	}
	if link == (Link{}) {
		return ""
	}
	checkpoint, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil {
		return "Pandbox could not confirm the room’s link."
	}
	if err := w.access(ctx, next.id, w.bound.Load()); err != nil {
		return "Pandbox could not confirm access to the new group."
	}
	dest, err := w.link(ctx, next)
	if err != nil {
		return "Pandbox could not check the new group’s room."
	}
	if dest != (Link{}) {
		return "The new group already has a Pandbox room."
	}
	if err := w.rekeyChatLink(ctx, old, next, link, checkpoint); err != nil {
		w.service.deps.Logger.Warn("could not move migrated Telegram room", "err", err)
		return "Pandbox could not confirm the room move."
	}
	return ""
}

func (w *worker) rekeyChatLink(ctx context.Context, old, next *room, link Link, checkpoint delivery.Checkpoint) error {
	old.output.Stop()
	old.stopPresence()
	old.menu, old.form, old.closing = nil, controlView{}, closeView{}
	moved := link
	moved.ChatID = next.id
	if err := w.service.deps.Links.MoveTelegramLink(ctx, link, checkpoint.Generation, next.id); err != nil {
		result, readErr := w.service.deps.Links.TelegramCheckpoint(ctx, moved)
		if readErr != nil || result.Generation != checkpoint.Generation {
			return err
		}
	}
	old.deliveryDelay.Store(nil)
	w.service.accessEpisodes.Delete(linkedRoom{link, checkpoint.Generation})
	w.clearLinkCommands(ctx, old.id)
	if current, err := w.service.deps.Conversations.Get(ctx, w.owner, moved.ConversationID); err == nil && current.ID == moved.ConversationID {
		w.installLinkCommands(ctx, moved, current.Paired())
	}
	next.menu, next.form, next.closing = nil, controlView{}, closeView{}
	next.stopWizardObserver()
	next.wizard = nil
	w.startPresence(ctx, next, moved)
	if err := w.followOutput(ctx, next, moved); err != nil {
		w.service.deps.Logger.Warn("could not follow output in migrated Telegram room", "err", err)
	}
	return nil
}
