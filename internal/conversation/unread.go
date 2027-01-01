package conversation

import (
	"context"
	"errors"
	"math"
	"strings"
)

// UnreadLimit is the largest unread count: it means more than 99.
const UnreadLimit = 100

// ErrReadPosition: a read place above the published events.
var ErrReadPosition = errors.New("read position is not published")

// CountsAsUnread reports an event the session list counts as a message: a
// text or a file of the primary. The store counts by the same rule.
func (e Event) CountsAsUnread() bool {
	if e.Role != Primary {
		return false
	}
	switch e.Type {
	case EventAgentFileExport:
		return true
	case EventAgentText:
		text, _ := e.Data["text"].(string)
		return strings.TrimSpace(text) != ""
	}
	return false
}

// ReadRepository keeps how far the owner has read each conversation, apart
// from the conversation: reading changes neither its state nor its activity.
type ReadRepository interface {
	// ReadThrough is the last sequence read, 0 when nothing was.
	ReadThrough(ctx context.Context, id string) (uint64, error)
	// AdvanceRead moves the place forward, never back, and reports whether it
	// moved.
	AdvanceRead(ctx context.Context, ownerID, id string, through uint64) (bool, error)
}

// MarkRead records that the owner has read a conversation, open or closed,
// through a published event. A place at or below the saved one changes
// nothing. The session list is told of every move, also of one whose
// answer was lost: it may be stored.
func (s *Service) MarkRead(ctx context.Context, ownerID, id string, through uint64) error {
	sessionID, err := s.repository.HistorySession(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if through > math.MaxInt64 {
		return ErrReadPosition
	}
	saved, err := s.repository.ReadThrough(ctx, id)
	if err != nil || through <= saved {
		return err
	}
	// The state's EventSeq may name events that still wait in the outbox:
	// nobody has seen those.
	published, err := s.repository.ConversationEventsEnd(ctx, id)
	if err != nil {
		return err
	}
	if through > published {
		return ErrReadPosition
	}
	moved, err := s.repository.AdvanceRead(ctx, ownerID, id, through)
	if (moved || err != nil) && s.readMoved != nil {
		s.readMoved(ownerID, sessionID)
	}
	return err
}
