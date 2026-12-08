package mattermost

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	roomTypingInterval = 5 * time.Second
	roomTypingTimeout  = time.Second
)

type roomTyping struct {
	chatintegrations.TypingWork
	next     time.Time
	failures int
}

func (s *roomTyping) observe(snapshot conversation.Snapshot, now time.Time) {
	s.Observe(snapshot, now)
}

func (s *roomTyping) send(ctx context.Context, now time.Time, send func(context.Context) error) error {
	if ctx.Err() != nil || now.Before(s.next) || !s.activeAt(now) {
		return nil
	}
	s.next = now.Add(roomTypingInterval)
	ctx, cancel := context.WithTimeout(ctx, roomTypingTimeout)
	defer cancel()
	err := send(ctx)
	if err == nil {
		s.failures = 0
		return nil
	}
	s.failures++
	delay := min(roomTypingInterval<<min(s.failures-1, 3), 30*time.Second)
	var rate rateLimitError
	if errors.As(err, &rate) {
		delay = max(delay, rate.wait)
	}
	s.next = now.Add(delay)
	return err
}

func (s *roomTyping) activeAt(now time.Time) bool {
	return s.ActiveAt(now)
}
