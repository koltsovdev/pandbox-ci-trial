package openai

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// MaxConcurrentTranscriptions bounds transcriptions across a Pandbox.
const MaxConcurrentTranscriptions = 4

// ErrBusy means the owner's transcription slot or every global slot stayed
// taken.
var ErrBusy = errors.New("another transcription is running")

// Admission allows one transcription per owner and a small number in all.
// The web composer and the chat bots share one Admission, so an owner's key is
// spent under one policy. TryAcquire refuses at once; Acquire waits.
type Admission struct {
	mu      sync.Mutex
	limit   int
	active  map[string]bool
	changed chan struct{}
}

func NewAdmission(limit int) *Admission {
	return &Admission{limit: limit, active: map[string]bool{}, changed: make(chan struct{})}
}

// TryAcquire takes the owner's slot only if it is free now.
func (a *Admission) TryAcquire(ownerID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.admit(ownerID)
}

// Acquire waits for the owner's slot until ctx ends, then returns ErrBusy.
func (a *Admission) Acquire(ctx context.Context, ownerID string) error {
	for {
		a.mu.Lock()
		if a.admit(ownerID) {
			a.mu.Unlock()
			return nil
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrBusy, ctx.Err())
		}
	}
}

func (a *Admission) Release(ownerID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.active, ownerID)
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *Admission) admit(ownerID string) bool {
	if a.active[ownerID] || len(a.active) >= a.limit {
		return false
	}
	a.active[ownerID] = true
	return true
}
