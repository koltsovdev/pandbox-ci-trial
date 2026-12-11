package terminal

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/session"
)

type closeRequest struct {
	ownerID, sessionID, terminalID, key string
	force                               bool
	authorize                           func(context.Context) error
}

// CloseTab accepts one durable close. Pending work survives transport loss.
func (s *Service) CloseTab(ctx context.Context, ownerID, terminalID, key string, force bool) (Record, CloseOperation, error) {
	record, err := s.Get(ctx, ownerID, terminalID)
	if err != nil {
		return Record{}, CloseOperation{}, err
	}
	if record.EffectivePurpose() != PurposeWorkspace {
		return Record{}, CloseOperation{}, ErrNotFound
	}
	op, err := s.closeWorkspace(ctx, closeRequest{ownerID: ownerID, sessionID: record.SessionID, terminalID: terminalID, key: key, force: force})
	current, loadErr := s.Get(ctx, ownerID, terminalID)
	if loadErr != nil && op.ID != "" && op.State != CloseFailed {
		return record, op, err
	}
	return current, op, errors.Join(err, loadErr)
}

func (s *Service) CloseHeadless(ctx context.Context, ownerID, sessionID, key string) (CloseOperation, error) {
	return s.CloseHeadlessAuthorized(ctx, ownerID, sessionID, key, nil)
}

// CloseHeadlessAuthorized rechecks a caller's revocable authority after
// acquiring the same workspace gate used for accepting a chat link change.
func (s *Service) CloseHeadlessAuthorized(ctx context.Context, ownerID, sessionID, key string, authorize func(context.Context) error) (CloseOperation, error) {
	record, err := s.sessions.Get(ctx, ownerID, sessionID)
	if err != nil {
		return CloseOperation{}, err
	}
	if record.LaunchMode != session.LaunchHeadless {
		return CloseOperation{}, ErrHeadlessCloseRequired
	}
	return s.closeWorkspace(ctx, closeRequest{ownerID: ownerID, sessionID: sessionID, key: key, authorize: authorize})
}

func (s *Service) closeWorkspace(ctx context.Context, request closeRequest) (CloseOperation, error) {
	ctx, cancel := s.guardMutation(ctx)
	defer cancel()
	if request.key == "" || len(request.key) > CloseKeyLimit {
		return CloseOperation{}, ErrInvalidCloseRequest
	}
	if s.closePolicy == nil {
		return CloseOperation{}, ErrClosePolicyUnavailable
	}
	release, err := s.acquireWorkspaceOperation(ctx, request.ownerID, request.sessionID)
	if err != nil {
		return CloseOperation{}, err
	}
	defer release()
	if request.authorize != nil {
		if err := request.authorize(ctx); err != nil {
			return CloseOperation{}, err
		}
	}
	attempt, err := s.loadCloseAttempt(ctx, request)
	if err != nil {
		return CloseOperation{}, err
	}
	return attempt.advance(ctx)
}
