package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// The operation key is persisted before Create. It closes the crash window
// between session admission and saving the returned session ID.
type claudeCheck struct {
	ID        string    `json:"id"`
	Revision  int64     `json:"revision"`
	SessionID string    `json:"session_id,omitempty"`
	Phase     string    `json:"phase"`
	StartedAt time.Time `json:"started_at"`
}
type claudeCheckSessions interface {
	Create(context.Context, session.CreateRequest) (session.Record, error)
	Get(context.Context, string, string) (session.Record, error)
	Delete(context.Context, string, string, bool) (session.CloseReport, error)
}
type claudeCheckRepository interface {
	session.EnvironmentAdmissionRepository
	SessionByIdempotencyKey(context.Context, string) (session.Record, error)
}

func (s *Service) ConfigureClaudeChecks(sessions claudeCheckSessions, repository claudeCheckRepository) {
	s.claudeCheckSessions, s.claudeCheckRepository = sessions, repository
}

// CheckClaudeConnection joins an existing owner operation. Only this explicit
// action issues an inference request; publication and rejection scans do not.
func (s *Service) CheckClaudeConnection(ctx context.Context, owner string) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(owner)
	lock.Lock()
	defer lock.Unlock()
	c, record, err := s.loadClaude(ctx, owner)
	if err != nil {
		return err
	}
	if c.Token == "" || c.PublishedRevision != c.Revision {
		return errors.New("claude token is not delivered")
	}
	if c.Check != nil {
		return nil
	}
	if s.claudeCheckSessions == nil || s.claudeCheckRepository == nil {
		return errors.New("claude check lifecycle is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return context.Canceled
	}
	check := claudeCheck{ID: appRuntime.NewRequestID("claude-check"), Revision: c.Revision, Phase: "prepare", StartedAt: time.Now().UTC()}
	c.Check = &check
	if err = s.saveClaude(ctx, owner, record, c); err != nil {
		return err
	}
	if s.claudeChecks == nil {
		s.claudeChecks = make(map[string]bool)
	}
	s.claudeChecks[check.ID] = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runClaudeCheck(owner, check)
		s.mu.Lock()
		delete(s.claudeChecks, check.ID)
		s.mu.Unlock()
		s.wakeClaudeCoordinator()
	}()
	return nil
}

func (s *Service) saveClaude(ctx context.Context, owner string, record credentials.Record, c claudeConnection) error {
	value, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, outcome, err := s.credentials.ReplaceIfCurrent(ctx, owner, record, value)
	if err == nil && outcome != credentials.WriteApplied {
		return errors.New("claude connection changed")
	}
	return err
}

func (s *Service) updateClaudeCheck(ctx context.Context, owner string, check claudeCheck, update func(*claudeConnection)) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(owner)
	lock.Lock()
	defer lock.Unlock()
	c, record, err := s.loadClaude(ctx, owner)
	if err != nil {
		return err
	}
	if c.Check == nil || c.Check.ID != check.ID {
		return errors.New("claude check changed")
	}
	update(&c)
	return s.saveClaude(ctx, owner, record, c)
}
