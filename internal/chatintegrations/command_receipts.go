package chatintegrations

import (
	"sync"
	"time"
)

const (
	commandPostReceiptTTL  = 10 * time.Minute
	maxCommandPostReceipts = 4096
)

// CommandPostKey identifies a provider message and, when scoped to a room, its link.
type CommandPostKey struct {
	Instance, Channel, Conversation, Generation, ID string
}

// CommandPostReceipts belongs to the service so it survives worker replacement.
type CommandPostReceipts struct {
	mu   sync.Mutex
	seen map[CommandPostKey]time.Time
}

// Admit rejects duplicates and fails closed when the receipt map is full.
func (r *CommandPostReceipts) Admit(key CommandPostKey, now time.Time) (admitted, full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = make(map[CommandPostKey]time.Time)
	}
	for key, expiry := range r.seen {
		if !now.Before(expiry) {
			delete(r.seen, key)
		}
	}
	if _, duplicate := r.seen[key]; duplicate {
		return false, false
	}
	if len(r.seen) >= maxCommandPostReceipts {
		return false, true
	}
	r.seen[key] = now.Add(commandPostReceiptTTL)
	return true, false
}
