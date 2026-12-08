package telegram

import (
	"context"
	"sync"
	"time"
)

const (
	bindingHelp          = "Send the code from Pandbox here to link your account."
	bindingRefused       = "Could not link this account. Check the code in Pandbox and try again."
	bindingReplyInterval = 20 * time.Second
	bindingReplyAge      = 2 * time.Minute
	bindingReplyCapacity = 128
)

type bindingReplyKey struct{ chat, message int64 }

// One bot receives binding input at a time. Keep the independent reply
// budget across poll-worker replacements for the same bot.
type bindingReplies struct {
	mu         sync.Mutex
	bot        int64
	seen       map[bindingReplyKey]time.Time
	next       time.Time
	quietUntil time.Time
}

func (r *bindingReplies) seenMessage(bot int64, key bindingReplyKey, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bot == bot && now.Before(r.seen[key])
}

func (r *bindingReplies) reserve(bot int64, key bindingReplyKey, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bot != bot {
		r.bot, r.seen = bot, nil
		r.next, r.quietUntil = time.Time{}, time.Time{}
	}
	for key, expires := range r.seen {
		if !now.Before(expires) {
			delete(r.seen, key)
		}
	}
	if _, duplicate := r.seen[key]; duplicate {
		return false
	}
	expires := now.Add(bindingReplyAge)
	if now.Before(r.quietUntil) || len(r.seen) >= bindingReplyCapacity {
		// Stay silent through the lifetime of input we could not record.
		r.quietUntil = expires
		return false
	}
	if r.seen == nil {
		r.seen = make(map[bindingReplyKey]time.Time)
	}
	r.seen[key] = expires
	if now.Before(r.next) {
		return false
	}
	r.next = now.Add(bindingReplyInterval)
	return true
}

func (w *worker) replyUnbound(m message, text string) {
	now := time.Now()
	sentAt := time.Unix(m.Date, 0)
	if w.bound.Load() != 0 || w.ctx.Err() != nil || !privateBindingSender(m) || m.ID <= 0 ||
		sentAt.Before(w.startedAt) || now.Sub(sentAt) >= bindingReplyAge {
		return
	}
	if !w.service.bindingReplies.reserve(w.config.BotID, bindingReplyKey{m.Chat.ID, m.ID}, now) {
		return
	}
	w.launch(func() {
		ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
		defer cancel()
		_ = w.botPacer.Attempt(ctx, func(context.Context) error {
			if w.bound.Load() != 0 || w.ctx.Err() != nil {
				return errAccessDenied
			}
			return nil
		}, func(ctx context.Context) error {
			_, err := w.client.send(ctx, sendMessage{ChatID: m.Chat.ID, ThreadID: m.ThreadID, Text: text})
			return err
		})
	})
}
