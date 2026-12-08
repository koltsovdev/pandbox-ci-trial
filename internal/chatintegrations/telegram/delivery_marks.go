package telegram

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const deliveryReadbackTimeout = 2 * time.Second
const deliveryMarkLimit = 64

// These marks let delivery notices reply to the original Telegram message.
// They belong to the active link reader and are discarded with it.
type deliveryMarks struct {
	mu      sync.Mutex
	pending map[string]deliveryMark
	recent  [deliveryMarkLimit]deliveryMark
	next    int
}

type deliveryMark struct {
	id        string
	messageID int64
}

func (m *deliveryMarks) register(id string, messageID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if messageID <= 0 || m.pending[id].messageID != 0 ||
		slices.ContainsFunc(m.recent[:], func(mark deliveryMark) bool { return mark.id == id }) || len(m.pending) >= deliveryMarkLimit {
		return false
	}
	if m.pending == nil {
		m.pending = make(map[string]deliveryMark)
	}
	m.pending[id] = deliveryMark{id: id, messageID: messageID}
	return true
}

func (m *deliveryMarks) settle(id string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mark := m.pending[id]
	if mark.messageID != 0 {
		delete(m.pending, id)
		m.recent[m.next] = mark
		m.next = (m.next + 1) % len(m.recent)
	}
}

func (m *deliveryMarks) messageID(id string) int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if messageID := m.pending[id].messageID; messageID != 0 {
		return messageID
	}
	for _, mark := range m.recent {
		if mark.id == id {
			return mark.messageID
		}
	}
	return 0
}

// The outcome event can arrive before SendMessage returns. Move that input to
// the recent marks as well so it cannot occupy a pending slot indefinitely.
func (w *worker) settleKnownDelivery(parent context.Context, link Link, reader *roomReader, accepted conversation.Message) {
	if !accepted.Finished() {
		ctx, cancel := context.WithTimeout(parent, deliveryReadbackTimeout)
		defer cancel()
		current, err := w.service.deps.Conversations.Message(ctx, w.owner, link.ConversationID, accepted.ID)
		if err != nil || current.ID != accepted.ID || !current.Finished() {
			return
		}
	}
	if reader.Context.Err() == nil {
		reader.Data.settle(accepted.ID)
	}
}
