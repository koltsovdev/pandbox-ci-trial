package integrations

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type claudeFailureKey struct{ owner, sessionID string }

// NotifyAgentFailure coalesces observations from one sandbox. It never blocks
// runtime projection and never enumerates other sandboxes.
func (s *Service) NotifyAgentFailure(owner, sessionID, kind string) {
	if kind != "claude" || owner == "" || sessionID == "" {
		return
	}
	s.mu.Lock()
	if !s.stopping {
		if s.claudeFailures == nil {
			s.claudeFailures = make(map[claudeFailureKey]struct{})
		}
		s.claudeFailures[claudeFailureKey{owner, sessionID}] = struct{}{}
	}
	s.mu.Unlock()
	s.wakeClaudeCoordinator()
}

func (s *Service) processClaudeFailures() {
	s.mu.Lock()
	pending := s.claudeFailures
	s.claudeFailures = nil
	s.mu.Unlock()
	for key := range pending {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		err := s.observeClaudeFailure(ctx, key)
		cancel()
		if err != nil {
			s.claudeLog(s.ctx, key.owner, "failure_event", "failed", 0, "", err, slog.String("sandbox_id", key.sessionID))
		}
	}
}

func (s *Service) observeClaudeFailure(ctx context.Context, key claudeFailureKey) error {
	if s.claudeSessions == nil {
		return nil
	}
	c, _, err := s.loadClaude(ctx, key.owner)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Token == "" || c.RejectedRevision == c.Revision {
		return nil
	}
	sandbox, err := s.claudeSessions.SessionByID(ctx, key.sessionID)
	if err != nil {
		return err
	}
	if sandbox.OwnerID != key.owner {
		return errors.New("claude failure owner mismatch")
	}
	health, err := s.readClaudeFailure(ctx, sandbox, c)
	if err != nil || health == nil {
		return err
	}

	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(key.owner)
	lock.Lock()
	defer lock.Unlock()
	current, record, err := s.loadClaude(ctx, key.owner)
	if err != nil {
		return err
	}
	// An observation for the replaced token cannot reject the new token.
	if !current.sameToken(health.Revision) {
		return nil
	}
	current.Health, current.RejectedRevision = *health, current.Revision
	err = s.saveClaudeReconciliation(ctx, record, current)
	s.claudeLog(ctx, key.owner, "failure_event", "reconnect_required", current.Revision, "", err, slog.String("sandbox_id", key.sessionID))
	return err
}
