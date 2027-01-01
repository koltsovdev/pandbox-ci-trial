package integrations

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (c claudeConnection) contextSettings() appRuntime.ClaudeContextSettings {
	if c.ContextSettings != nil {
		return *c.ContextSettings
	}
	return appRuntime.DefaultClaudeContextSettings()
}

// The projection revision covers both the token and launch settings, while
// TokenRevision is the projection revision that last replaced the token.
// Checks and provider-rejection evidence are fenced on the token, so a
// settings-only save neither interrupts them as a token change nor discards them.
func (c claudeConnection) tokenRevision() int64 {
	if c.TokenRevision > 0 {
		return c.TokenRevision
	}
	return c.Revision
}

// sameToken reports whether a check or observation made under revision still
// describes the current token.
func (c claudeConnection) sameToken(revision int64) bool {
	return c.tokenRevision() <= revision && revision <= c.Revision
}

// advanceSettings publishes new launch settings for the same token.
func (c *claudeConnection) advanceSettings(settings appRuntime.ClaudeContextSettings) {
	rejected := c.RejectedRevision == c.Revision && c.Revision > 0
	c.TokenRevision = c.tokenRevision()
	c.Revision++
	c.ContextSettings = &settings
	if rejected {
		c.RejectedRevision = c.Revision
	}
}

// ErrClaudeContextDeliveryPending reports settings that were saved durably but
// not yet delivered; the coordinator retries delivery.
var ErrClaudeContextDeliveryPending = errors.New("claude context settings saved; delivery pending")

func (s *Service) SetClaudeContextSettings(ctx context.Context, owner string, settings appRuntime.ClaudeContextSettings, checks ...WriteCheck) error {
	if !settings.Valid() {
		return credentials.ErrInvalidInput
	}
	if err := s.saveClaudeContextSettings(ctx, owner, settings, checks); err != nil {
		return err
	}
	defer s.notifyWorkspace(owner)
	if err := s.reconcileClaude(ctx, owner); err != nil {
		s.wakeClaudeCoordinator()
		return errors.Join(ErrClaudeContextDeliveryPending, err)
	}
	return nil
}
func (s *Service) saveClaudeContextSettings(ctx context.Context, owner string, settings appRuntime.ClaudeContextSettings, checks []WriteCheck) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(owner)
	lock.Lock()
	defer lock.Unlock()
	for {
		c, record, err := s.loadClaude(ctx, owner)
		missing := errors.Is(err, credentials.ErrNotFound)
		if err != nil && !missing {
			return err
		}
		c.advanceSettings(settings)
		value, _ := json.Marshal(c)
		if err := mayWrite(ctx, checks); err != nil {
			return err
		}
		var outcome credentials.WriteOutcome
		if missing {
			_, outcome, err = s.credentials.Create(ctx, owner, "claude", "default", value)
		} else {
			_, outcome, err = s.credentials.ReplaceIfCurrent(ctx, owner, record, value)
		}
		if err != nil {
			s.deliverUnconfirmedClaude(ctx, owner, "save_context", err)
			return err
		}
		if outcome == credentials.WriteApplied {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}
