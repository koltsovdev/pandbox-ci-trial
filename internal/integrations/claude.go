package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

type ClaudeConnectionStatus struct {
	ContextSettings    appRuntime.ClaudeContextSettings `json:"context_settings"`
	CanLaunch          bool                             `json:"can_launch"`
	State              string                           `json:"state"`
	Reason             string                           `json:"reason"`
	Revision           int64                            `json:"revision"`
	CheckedAt          *time.Time                       `json:"checked_at"`
	AuthMethod         string                           `json:"auth_method,omitempty"`
	Published          bool                             `json:"published"`
	CheckRunning       bool                             `json:"check_running"`
	CheckStage         string                           `json:"check_stage,omitempty"`
	Diagnostic         string                           `json:"diagnostic,omitempty"`
	SubscriptionLimits *agents.SubscriptionUsage        `json:"subscription_limits,omitempty"`
	// CheckPhase is the check a new one would join, cleanup included. The
	// browser is told only of the phases before cleanup.
	CheckPhase string `json:"-"`
}
type claudeConnection struct {
	ContextSettings   *appRuntime.ClaudeContextSettings `json:"context_settings,omitempty"`
	Revision          int64                             `json:"revision"`
	TokenRevision     int64                             `json:"token_revision,omitempty"`
	Token             string                            `json:"token,omitempty"`
	PublishedRevision int64                             `json:"published_revision"`
	// TokenPublishedAt is when the current token was first delivered: a
	// process started later uses it. Absent in older records.
	TokenPublishedAt   *time.Time             `json:"token_published_at,omitempty"`
	Health             ClaudeConnectionStatus `json:"health"`
	PublicationFailure string                 `json:"publication_failure,omitempty"`
	RejectedRevision   int64                  `json:"rejected_revision,omitempty"`
	Check              *claudeCheck           `json:"check,omitempty"`
}
type claudeSessions interface {
	SessionByID(context.Context, string) (session.Record, error)
}

func (s *Service) ConfigureClaude(image string, sessions claudeSessions) {
	s.claudeImage, s.claudeSessions = image, sessions
}
func (s *Service) loadClaude(ctx context.Context, owner string) (claudeConnection, credentials.Record, error) {
	value, record, err := s.credentials.GetRecord(ctx, owner, "claude", "default")
	if err != nil {
		return claudeConnection{}, record, err
	}
	var connection claudeConnection
	if json.Unmarshal(value, &connection) != nil || connection.Revision < 1 {
		return connection, record, errors.New("invalid Claude connection")
	}
	return connection, record, nil
}
func (s *Service) claudeStatus(ctx context.Context, owner string) (ClaudeConnectionStatus, error) {
	c, _, err := s.loadClaude(ctx, owner)
	if errors.Is(err, credentials.ErrNotFound) {
		return ClaudeConnectionStatus{State: "not_connected", ContextSettings: appRuntime.DefaultClaudeContextSettings()}, nil
	}
	if err != nil {
		return ClaudeConnectionStatus{}, err
	}
	if c.Token == "" {
		return ClaudeConnectionStatus{State: "not_connected", Revision: c.Revision, ContextSettings: c.contextSettings()}, nil
	}
	status := c.Health
	status.ContextSettings = c.contextSettings()
	status.Revision = c.Revision
	status.Published = c.PublishedRevision == c.Revision
	// Old local-auth observations are not evidence of provider acceptance.
	if status.State == "" || status.State == "unavailable" || status.State == "checking" || status.Reason == "local_auth_status" || status.Reason == "oauth_not_configured" {
		status.State, status.Reason, status.CheckedAt = "saved", "token_delivered", nil
	}
	if c.RejectedRevision == c.Revision || c.Health.Reason == "provider_authentication_failed" {
		status.State, status.Reason = "reconnect_required", "provider_authentication_failed"
	}
	if !status.Published {
		status.State, status.Reason = "publishing", "publication_pending"
		if c.PublicationFailure != "" {
			status.State, status.Reason = "publication_failed", c.PublicationFailure
		}
	}
	if c.Check != nil && c.sameToken(c.Check.Revision) {
		status.CheckPhase = c.Check.Phase
		if c.Check.Phase != "cleanup" {
			status.CheckRunning, status.CheckStage = true, c.Check.Phase
		}
	}

	status.SubscriptionLimits = s.shownLimits(ctx, owner, agents.Claude, c.limitsAccount())
	status.CanLaunch = c.Token != "" && c.RejectedRevision != c.Revision && c.Health.Reason != "provider_authentication_failed" && status.Published
	return status, nil
}

// ClaudeTokenLimit is the longest subscription token, in characters.
const ClaudeTokenLimit = 16384

func (s *Service) ConnectClaude(ctx context.Context, owner, token string, checks ...WriteCheck) error {
	token = strings.TrimSpace(token)
	if len(token) == 0 || len(token) > ClaudeTokenLimit || strings.ContainsAny(token, "\r\n\t ") {
		return fmt.Errorf("%w: %w", ErrTokenRefused, credentials.ErrInvalidInput)
	}
	return s.replaceClaude(ctx, owner, token, checks)
}
func (s *Service) replaceClaude(ctx context.Context, owner, token string, checks []WriteCheck) error {
	if err := s.saveClaudeToken(ctx, owner, token, checks); err != nil {
		return err
	}
	// Saving is durable even when delivery fails; expose publication_failed and
	// retry in the coordinator. A successful request delivers without a timer.
	if err := s.reconcileClaude(ctx, owner); err != nil {
		s.claudeLog(ctx, owner, "reconcile", "retry", 0, "", err)
	}
	s.wakeClaudeCoordinator()
	return nil
}

func (s *Service) saveClaudeToken(ctx context.Context, owner, token string, checks []WriteCheck) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	lock := s.ownerCommitLock(owner)
	lock.Lock()
	defer lock.Unlock()
	for {
		old, record, err := s.loadClaude(ctx, owner)
		if err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return err
		}
		settings := old.contextSettings()
		next := claudeConnection{Revision: old.Revision + 1, TokenRevision: old.Revision + 1, Token: token, Health: ClaudeConnectionStatus{State: "saved"}, Check: old.Check, ContextSettings: &settings}
		value, _ := json.Marshal(next)
		if err := mayWrite(ctx, checks); err != nil {
			return err
		}
		var outcome credentials.WriteOutcome
		if errors.Is(err, credentials.ErrNotFound) {
			_, outcome, err = s.credentials.Create(ctx, owner, "claude", "default", value)
		} else {
			_, outcome, err = s.credentials.ReplaceIfCurrent(ctx, owner, record, value)
		}
		if err != nil {
			s.deliverUnconfirmedClaude(ctx, owner, "save", err)
			return err
		}
		if outcome == credentials.WriteApplied {
			s.claudeLog(ctx, owner, "save", "saved", next.Revision, "", nil)
			s.forgetLimits(ctx, owner, agents.Claude)
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// deliverUnconfirmedClaude follows a failed write that may have been saved. The
// coordinator delivers whatever the store holds now; the
// write itself is never repeated. A disconnect saved this way would otherwise
// leave the old token in the sandboxes' volume until the next launch.
func (s *Service) deliverUnconfirmedClaude(ctx context.Context, owner, stage string, err error) {
	if !writeoutcome.MayHaveSaved(err) {
		return
	}
	s.claudeLog(ctx, owner, stage, "unconfirmed", 0, "", err)
	s.wakeClaudeCoordinator()
}

func (s *Service) CheckClaudeLaunch(ctx context.Context, owner string) error {
	if err := s.reconcileClaude(ctx, owner); err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return &appRuntime.AgentLaunchError{Kind: agents.Claude}
		}
		return &appRuntime.AgentLaunchError{Kind: agents.Claude, Unavailable: true}
	}
	c, _, err := s.loadClaude(ctx, owner)
	if err != nil || c.Token == "" || (c.Health.Reason == "provider_authentication_failed" || c.RejectedRevision == c.Revision) {
		return &appRuntime.AgentLaunchError{Kind: agents.Claude}
	}
	return nil
}
