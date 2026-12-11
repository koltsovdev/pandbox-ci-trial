package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const typingInterval = 4 * time.Second

func (p *roomPresence) runTyping(ctx context.Context, updates <-chan conversation.Snapshot) {
	var next time.Time
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	var work chatintegrations.TypingWork
	for ctx.Err() == nil {
		var tick <-chan time.Time
		if work.ActiveAt(time.Now()) && work.ActiveAt(next) {
			timer.Reset(time.Until(next))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case observed := <-updates:
			work.Observe(observed, time.Now())
		case <-tick:
			select {
			case observed := <-updates:
				work.Observe(observed, time.Now())
			default:
			}
		}
		timer.Stop()
		if time.Now().Before(next) {
			continue
		}
		if !work.ActiveAt(time.Now()) {
			continue
		}
		write, cancel := context.WithTimeout(ctx, typingInterval)
		err := p.write(write, func(ctx context.Context, _ chatMember) error {
			fresh, err := p.snapshot(ctx)
			if err != nil {
				return err
			}
			previous := work
			now := time.Now()
			work.Observe(fresh, now)
			if work.StillActive(previous, now) {
				if err := p.checkWrite(ctx); err != nil {
					return err
				}
				return p.worker.client.sendTyping(ctx, p.room.id)
			}
			return nil
		})
		cancel()
		next = time.Now().Add(typingInterval)
		var rate delivery.RateLimited
		var membership membershipUnavailable
		if errors.As(err, &rate) {
			next = time.Now().Add(max(rate.RetryAfter, typingInterval))
		} else if errors.As(err, &membership) {
			next = time.Now().Add(max(membership.retryAfter, typingInterval))
		}
	}
}
