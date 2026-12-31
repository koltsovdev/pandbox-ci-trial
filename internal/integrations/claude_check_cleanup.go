package integrations

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"log/slog"
)

func (s *Service) recoverClaudeCheck(ctx context.Context, owner string) error {
	c, _, err := s.loadClaude(ctx, owner)
	if err != nil || c.Check == nil {
		return err
	}
	check := *c.Check
	s.mu.Lock()
	active := s.claudeChecks[check.ID]
	s.mu.Unlock()
	if active {
		return nil
	}
	if err = s.updateClaudeCheck(ctx, owner, check, func(c *claudeConnection) {
		if c.Check.Phase != "cleanup" && c.sameToken(check.Revision) && c.RejectedRevision != c.Revision && c.Health.Reason != "provider_authentication_failed" {
			c.Health = ClaudeConnectionStatus{State: "check_failed", Reason: "check_interrupted", Revision: c.Revision}
		}
		c.Check.Phase = "cleanup"
	}); err != nil {
		return err
	}
	return s.cleanupClaudeCheck(ctx, owner, check)
}

func (s *Service) cleanupClaudeCheck(ctx context.Context, owner string, check claudeCheck) error {
	if s.claudeCheckRepository == nil || s.claudeCheckSessions == nil {
		return errors.New("claude check lifecycle is unavailable")
	}
	// Lookup by the durable admission key even if Create's response was lost.
	sandbox, err := s.claudeCheckRepository.SessionByIdempotencyKey(ctx, check.ID)
	var reserved *session.CreationReservation
	switch {
	case errors.As(err, &reserved):
		if reserved.OwnerID != owner {
			return errors.New("claude check owner mismatch")
		}
	case errors.Is(err, session.ErrNotFound):
	case err != nil:
		return err
	default:
		if sandbox.OwnerID != owner {
			return errors.New("claude check owner mismatch")
		}
		_, err = s.claudeCheckSessions.Delete(ctx, owner, sandbox.ID, true)
		// Pending means the normal lifecycle owns a durable deletion intent.
		if err != nil && !errors.Is(err, session.ErrOperationPending) && !errors.Is(err, session.ErrNotFound) {
			return err
		}
	}
	err = s.updateClaudeCheck(ctx, owner, check, func(c *claudeConnection) { c.Check = nil })
	s.claudeLog(ctx, owner, "cleanup", "accepted", check.Revision, check.ID, err)
	return err
}

func (s *Service) claudeLog(ctx context.Context, owner, stage, outcome string, revision int64, operation string, err error, extra ...slog.Attr) {
	attrs := []slog.Attr{slog.String("event", "claude_connection_operation"), slog.String("owner_id", diagnostics.ID(owner)), slog.String("stage", stage), slog.String("outcome", outcome), slog.Int64("credential_revision", revision), slog.String("operation_id", operation)}
	attrs = append(attrs, extra...)
	attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
	}
	s.logger.LogAttrs(ctx, level, "Claude connection operation", attrs...)
}
