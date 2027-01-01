package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrSandboxClosing: a close of the sandbox is under way, so no
// new conversation claims it.
var ErrSandboxClosing = errors.New("sandbox is closing")

const (
	ReasonSandboxClosed           = "sandbox_closed"
	ReasonSandboxDeleteIncomplete = "sandbox_delete_incomplete"
	ReasonProcessStopped          = "process_stopped"

	// Two attempts and the pause fit within the lifecycle controller's budget.
	deletionPreparationAttemptTimeout = time.Second
	deletionPreparationRetryPause     = 150 * time.Millisecond
)

// SessionFence serializes a new conversation's claim of a sandbox with the
// acceptance of that sandbox's close; the terminal service is
// one.
type SessionFence interface {
	// HoldSessionForConversation holds the owner's sandbox against a close
	// being accepted until release is called, and reports closing while a
	// close of it fences new conversations (stopping, closing, question,
	// deleting, deleted). Only an admitted claim holds the sandbox: release
	// is nil when closing or err is set (the fence holds nothing then). An
	// error is never "not closing".
	HoldSessionForConversation(ctx context.Context, ownerID, sessionID string) (release func(), closing bool, err error)
}

// SetSessionFence binds the close fence. It is set once, before the
// service takes creates.
func (s *Service) SetSessionFence(fence SessionFence) { s.fence = fence }

// holdSession holds the sandbox for a conversation's insert: refused with
// ErrSandboxClosing while a close of it is under way, ErrSandboxCheck when
// that could not be read.
func (s *Service) holdSession(ctx context.Context, ownerID, sessionID string) (func(), error) {
	if s.inputPaused(sessionID) {
		return nil, ErrSandboxClosing
	}
	if s.fence == nil {
		return func() {}, nil
	}
	release, closing, err := s.fence.HoldSessionForConversation(ctx, ownerID, sessionID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSandboxCheck, err)
	}
	if closing {
		return nil, ErrSandboxClosing
	}
	return release, nil
}

// OpenConversationID returns the ID of an open conversation of the owner's
// sandbox (not stopped or failed, also one stored before its open-session
// claim), "" when there is none. A failed read is an error, never "none".
func (s *Service) OpenConversationID(ctx context.Context, ownerID, sessionID string) (string, error) {
	return s.repository.OpenConversationIDOn(ctx, ownerID, sessionID)
}

// PrepareSandboxDeletion tries to save the conversation's stop intent before
// runtime removal. Retry recovery or a timed-out attempt once within the
// controller's preparation budget.
func (s *Service) PrepareSandboxDeletion(ctx context.Context, ownerID, sessionID string) error {
	for attempt := 0; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, deletionPreparationAttemptTimeout)
		err := s.prepareSandboxDeletion(attemptCtx, ownerID, sessionID)
		cancel()
		if attempt == 1 || (!errors.Is(err, ErrRecovering) && !errors.Is(err, context.DeadlineExceeded)) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(deletionPreparationRetryPause):
		}
	}
}

func (s *Service) prepareSandboxDeletion(ctx context.Context, ownerID, sessionID string) error {
	id, err := s.OpenConversationID(ctx, ownerID, sessionID)
	if err != nil || id == "" {
		return err
	}
	r, err := s.liveRunner(id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = r.call(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return r.saveStopIntent(StatusStopped, ReasonSandboxClosed)
	})
	if errors.Is(err, ErrStopped) {
		return nil // the runner ended after the lookup
	}
	return err
}

// StopConversation makes sure the stop intent of the owner's conversation
// is saved (Stop, idempotent) and reports whether its terminal status is
// saved: its processes' end confirmed and its executions settled. That is
// all a sandbox close waits for; outstanding persistence (Settled) is not.
func (s *Service) StopConversation(ctx context.Context, ownerID, id string) (bool, error) {
	c, err := s.Stop(ctx, ownerID, id)
	if err != nil {
		return false, err
	}
	return c.Status.Terminal(), nil
}
