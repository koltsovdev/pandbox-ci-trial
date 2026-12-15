package terminal

import (
	"context"
	"errors"
)

// CloseConversations is the conversation engine as needed for a sandbox close.
// The close stops the sandbox's open conversation and goes on
// only once its end is confirmed.
type CloseConversations interface {
	// OpenConversationID returns the ID of an open conversation of the
	// owner's sandbox, "" when there is none. A failed read is an error,
	// never "none".
	OpenConversationID(ctx context.Context, ownerID, sessionID string) (string, error)
	// StopConversation makes sure the conversation's stop intent is saved
	// (idempotent) and reports whether its terminal status is saved.
	StopConversation(ctx context.Context, ownerID, id string) (bool, error)
}

// WithCloseConversations binds the conversation engine before close
// recovery starts. Without it a sandbox close stays stopping.
func WithCloseConversations(conversations CloseConversations) Option {
	return func(service *Service) { service.closeConversations = conversations }
}

var errCloseConversationsUnavailable = errors.New("close conversations are unavailable")

// closeConversationStops bounds the conversations one advance stops in
// turn: each found open again after its stop reported it ended would be
// an inconsistent store, and the close waits for the next pass.
const closeConversationStops = 4

// stopConversations makes sure the sandbox has no open conversation before
// its close goes on, and reports whether that is so: the close is then
// closing (saved). While a conversation is open the close is saved
// stopping first, its stop is asked (again after a failed or unknown
// attempt), and the close waits until its terminal status is saved. A
// failed lookup or stop is an error: the close stays as it is, pending.
func (a *closeAttempt) stopConversations(ctx context.Context) (bool, error) {
	conversations := a.service.closeConversations
	if conversations == nil {
		return false, errCloseConversationsUnavailable
	}
	for range closeConversationStops {
		id, err := conversations.OpenConversationID(ctx, a.operation.OwnerID, a.operation.SessionID)
		if err != nil {
			return false, err
		}
		if id == "" {
			return true, a.saveState(ctx, CloseClosing)
		}
		if err := a.saveState(ctx, CloseStopping); err != nil {
			return false, err
		}
		ended, err := conversations.StopConversation(ctx, a.operation.OwnerID, id)
		if err != nil || !ended {
			return false, err
		}
	}
	return false, nil
}

// saveState stores the close in state, unless it is in it already.
func (a *closeAttempt) saveState(ctx context.Context, state CloseState) error {
	if a.operation.State == state {
		return nil
	}
	next := a.operation
	next.State = state
	if err := a.repository.SaveTabClose(ctx, next); err != nil {
		return err
	}
	a.operation = next
	return nil
}

// HoldSessionForConversation holds the owner's sandbox for a new
// conversation's claim, under the same gate as the acceptance
// of its close, and reports closing while a close of it fences new
// conversations. The caller releases the hold once its claim is stored;
// a refused or failed claim holds nothing and gets no release.
func (s *Service) HoldSessionForConversation(ctx context.Context, ownerID, sessionID string) (func(), bool, error) {
	repository, ok := s.repository.(PendingCloseRepository)
	if !ok {
		return nil, false, ErrClosePolicyUnavailable
	}
	release, err := s.acquireWorkspaceOperation(ctx, ownerID, sessionID)
	if err != nil {
		return nil, false, err
	}
	closes, err := repository.PendingTabCloses(ctx, CloseFilter{OwnerID: ownerID, SessionID: sessionID, Fencing: true})
	if err != nil {
		release()
		return nil, false, err
	}
	for _, op := range closes {
		if op.OwnerID == ownerID && op.SessionID == sessionID && op.State.fencesConversations() {
			release()
			return nil, true, nil
		}
	}
	return release, false, nil
}

// HoldSessionForChatUnlink serializes removing a link against Close and a
// link insert. Detaching a chat is allowed while its sandbox is closing.
func (s *Service) HoldSessionForChatUnlink(ctx context.Context, ownerID, sessionID string) (func(), error) {
	return s.acquireWorkspaceOperation(ctx, ownerID, sessionID)
}
