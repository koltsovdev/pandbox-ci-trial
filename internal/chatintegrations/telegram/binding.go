package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
)

const linkedConfirmation = "Pandbox is linked to your account."

func startCommand(text, botUsername string) (command, bare bool) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return false, false
	}
	if words[0] == "/start" {
		return true, len(words) == 1
	}
	if target, ok := strings.CutPrefix(words[0], "/start@"); ok {
		return true, len(words) == 1 && target != "" && strings.EqualFold(target, botUsername)
	}
	return false, false
}

func privateBindingSender(m message) bool {
	return m.Chat.Type == chatPrivate && m.From != nil && m.From.ID > 0 && !m.From.IsBot &&
		m.SenderChat == nil && m.Chat.ID == m.From.ID
}

func (w *worker) handlePrivateBinding(m message) {
	codeShaped := chatintegrations.IsBindingCode(m.Text)
	command, bare := startCommand(m.Text, w.config.Username)
	switch {
	case !privateBindingSender(m):
		w.logPrivateBinding("invalid_sender", true, codeShaped, false)
	case m.ID <= 0 || m.Date <= 0:
		w.logPrivateBinding("invalid_message", false, codeShaped, false)
	case command:
		if bare {
			w.replyUnbound(m, bindingHelp)
		}
	case !codeShaped:
		w.logPrivateBinding("unrecognized_format", false, false, false)
	default:
		if w.service.bindingReplies.seenMessage(w.config.BotID, bindingReplyKey{m.Chat.ID, m.ID}, time.Now()) {
			return
		}
		w.logPrivateBinding("redeem", false, true, true)
		if outcome := w.redeem(m); outcome == string(chatintegrations.BindingRejected) || outcome == "credentials_read_failed" {
			w.replyUnbound(m, bindingRefused)
		}
	}
}

func (w *worker) logPrivateBinding(reason string, invalidSender, codeShaped, reachedRedeem bool) {
	if w.service.codes.PendingUntil(instance(w.config.BotID)) == nil {
		return
	}
	w.service.deps.Logger.Info("Telegram private message during owner binding",
		"event", "telegram_binding_ingress", "disposition", reason,
		"dm_received_count", 1, "invalid_sender", invalidSender,
		"code_shaped", codeShaped, "reached_redeem", reachedRedeem)
}

func (w *worker) discardExposedCode(value string, sentAt int64) {
	if !chatintegrations.IsBindingCode(value) {
		return
	}
	s := w.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker == w && w.ctx.Err() == nil && w.bound.Load() == 0 {
		s.codes.Check(instance(w.config.BotID), value, chatintegrations.BindingMessage{
			SentAt: time.Unix(sentAt, 0), Precision: time.Second,
		})
	}
}

func (w *worker) confirmBinding(m message) {
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	defer cancel()
	err := w.send(ctx, w.room(m.Chat.ID), sendMessage{ChatID: m.Chat.ID, ThreadID: m.ThreadID, Text: linkedConfirmation},
		func(ctx context.Context) error { return w.access(ctx, m.Chat.ID, w.bound.Load()) })
	outcome := "sent"
	if err != nil {
		outcome = "unconfirmed"
	}
	w.service.deps.Logger.Info("Telegram owner binding confirmation",
		"event", "telegram_binding_confirmation", "outcome", outcome)
}
