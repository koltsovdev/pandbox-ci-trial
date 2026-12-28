package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"time"
)

// Wake only for a credential mutation, failed task/terminal event, or retry.
// A successful pass leaves no timer and performs no background runtime exec.
func (s *Service) runClaudeCoordinator() {
	defer s.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	var retry <-chan time.Time = timer.C
	delay := time.Second
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.claudeWake:
		case <-retry:
		}
		// Startup and a queued save represent the same pending work.
		select {
		case <-s.claudeWake:
		default:
		}
		timer.Stop()
		retry = nil
		err := s.tickClaudeCoordinator()
		s.processClaudeFailures()
		if err != nil {
			timer.Reset(delay)
			retry = timer.C
			delay = min(delay*2, time.Minute)
		} else {
			delay = time.Second
		}
	}
}

func (s *Service) wakeClaudeCoordinator() {
	select {
	case s.claudeWake <- struct{}{}:
	default:
	}
}

func (s *Service) reconcileClaude(ctx context.Context, owner string) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(owner)
	lock.Lock()
	defer lock.Unlock()
	c, record, err := s.loadClaude(ctx, owner)
	if err != nil {
		return err
	}
	if err := s.publishClaudeRevision(ctx, owner, &c); err != nil {
		return errors.Join(err, s.saveClaudePublicationFailure(ctx, record, c))
	}

	return s.saveClaudeReconciliation(ctx, record, c)
}

func (s *Service) publishClaudeRevision(ctx context.Context, owner string, c *claudeConnection) error {
	// Publish defaults into the durable projection once for an existing connection.
	// Recreating workspace containers does not recreate their shared auth volume.
	if c.ContextSettings == nil {
		c.advanceSettings(appRuntime.DefaultClaudeContextSettings())
	}
	if c.PublishedRevision == c.Revision {
		return nil
	}
	s.claudeLog(ctx, owner, "publish", "started", c.Revision, "", nil)
	err := s.deliverClaudeRevision(ctx, owner, *c)
	outcome := applyClaudePublication(c, err)
	s.claudeLog(ctx, owner, "publish", outcome, c.Revision, "", err)
	return err
}
func applyClaudePublication(c *claudeConnection, err error) string {
	if err == nil {
		if c.PublishedRevision < c.tokenRevision() {
			now := time.Now().UTC()
			c.TokenPublishedAt = &now
		}
		c.PublishedRevision, c.PublicationFailure = c.Revision, ""
		return "delivered"
	}
	c.PublicationFailure = "publication_failed"
	var classified diagnostics.ParameterFailure
	if errors.As(err, &classified) {
		c.PublicationFailure = classified.DiagnosticCode()
	}
	return "failed"
}

func (s *Service) deliverClaudeRevision(ctx context.Context, owner string, c claudeConnection) error {
	publisher, ok := s.runtime.(appRuntime.ClaudeAuthPublisher)
	if !ok {
		return errors.New("publisher_unavailable")
	}
	return publisher.PublishClaudeAuth(ctx, s.claudeImage, owner, c.Revision, []byte(c.Token), c.contextSettings())
}
func (s *Service) saveClaudePublicationFailure(ctx context.Context, record credentials.Record, c claudeConnection) error {
	value, _ := json.Marshal(c)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	saveCtx, release := s.guardMutation(saveCtx)
	defer release()
	_, _, err := s.credentials.ReplaceIfCurrent(saveCtx, record.OwnerID, record, value)
	return err
}
func (s *Service) tickClaudeCoordinator() error {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	_, record, err := s.credentials.GetRecordByID(ctx, "claude:default")
	if errors.Is(err, credentials.ErrNotFound) {
		return nil
	}
	if err != nil {
		s.claudeLog(ctx, record.OwnerID, "load", "failed", 0, "", err)
		return err
	}
	return s.recoverAndReconcileClaude(ctx, record.OwnerID)
}

func (s *Service) recoverAndReconcileClaude(ctx context.Context, owner string) error {
	cleanupErr := s.recoverClaudeCheck(ctx, owner)
	if cleanupErr != nil {
		s.claudeLog(ctx, owner, "cleanup", "retry", 0, "", cleanupErr)
	}
	publicationErr := s.reconcileClaude(ctx, owner)
	if publicationErr != nil {
		s.claudeLog(ctx, owner, "reconcile", "failed", 0, "", publicationErr)
	}
	return errors.Join(cleanupErr, publicationErr)
}

func (s *Service) saveClaudeReconciliation(ctx context.Context, record credentials.Record, c claudeConnection) error {
	value, _ := json.Marshal(c)
	_, outcome, err := s.credentials.ReplaceIfCurrent(ctx, record.OwnerID, record, value)
	if err == nil && outcome != credentials.WriteApplied {
		return errors.New("claude connection changed")
	}
	return err
}
