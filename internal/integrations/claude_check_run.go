package integrations

import (
	"context"
	"encoding/json"
	"errors"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"log/slog"
	"strconv"
	"time"
)

func (s *Service) runClaudeCheck(owner string, check claudeCheck) {
	ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
	defer cancel()
	result := ClaudeConnectionStatus{State: "check_failed", Reason: "check_interrupted", Revision: check.Revision}
	s.claudeLog(ctx, owner, "check", "started", check.Revision, check.ID, nil)
	defer func() { s.finishClaudeCheck(owner, check, result) }()
	sandbox, reason := s.prepareClaudeCheck(ctx, owner, &check)
	if reason != "" {
		result.Reason = reason
		return
	}
	result = s.requestClaudeCheck(ctx, owner, check, sandbox)
}
func (s *Service) finishClaudeCheck(owner string, check claudeCheck, result ClaudeConnectionStatus) {
	now := time.Now().UTC()
	result.CheckedAt = &now
	// Finish independently of the request/work timeout. Mutation fencing still
	// applies during shutdown or loss of manager authority.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(s.ctx), 10*time.Second)
	defer finishCancel()
	err := s.updateClaudeCheck(finishCtx, owner, check, func(c *claudeConnection) {
		c.Check.Phase = "cleanup"
		applyClaudeCheckResult(c, check, result, now)
	})
	s.claudeLog(finishCtx, owner, "check", result.Reason, check.Revision, check.ID, err, slog.Int64("duration_ms", time.Since(check.StartedAt).Milliseconds()), slog.String("sandbox_id", check.SessionID))
	if err == nil {
		if err = s.cleanupClaudeCheck(finishCtx, owner, check); err != nil {
			s.claudeLog(finishCtx, owner, "cleanup", "retry", check.Revision, check.ID, err)
		}
	}
}
func (s *Service) requestClaudeCheck(ctx context.Context, owner string, check claudeCheck, sandbox session.Record) ClaudeConnectionStatus {
	if reason := s.prepareClaudeRequest(ctx, owner, check); reason != "" {
		return ClaudeConnectionStatus{State: "check_failed", Reason: reason, Revision: check.Revision}
	}
	s.claudeLog(ctx, owner, "run_check", "started", check.Revision, check.ID, nil, slog.String("sandbox_id", sandbox.ID), slog.String("runtime_incarnation", sandbox.RuntimeIncarnation))
	output, err := appRuntime.RunManaged(ctx, s.agentRuntime, sandbox.RuntimeIdentity(), appRuntime.RunRequest{
		Argv: []string{"/usr/local/bin/node", "/opt/pandbox/runtime/claude-connection-check.mjs", strconv.FormatInt(check.Revision, 10)}, WorkingDir: "/tmp", Timeout: 35 * time.Second,
	})
	result := interpretClaudeCheck(output.Stdout, err)
	result.Revision = check.Revision
	if err != nil {
		s.claudeLog(ctx, owner, "run_check", result.Reason, check.Revision, check.ID, err)
	}
	return result
}

// Keep the durable phase and revision fence immediately before dispatch. The
// launcher also checks the atomic generation actually read during rotation.
func (s *Service) prepareClaudeRequest(ctx context.Context, owner string, check claudeCheck) string {
	if err := s.updateClaudeCheck(ctx, owner, check, func(c *claudeConnection) { c.Check.Phase = "request" }); err != nil {
		return "check_state_failed"
	}
	current, _, err := s.loadClaude(ctx, owner)
	if err != nil || !current.sameToken(check.Revision) {
		return "token_replaced"
	}
	if current.Revision != check.Revision {
		return claudeSettingsChanged
	}
	return ""
}

// The launcher fences on the published generation, so a settings-only save
// during the request also exits as token_replaced although the token is unchanged.
const claudeSettingsChanged = "settings_changed"

func interpretClaudeCheck(output []byte, err error) ClaudeConnectionStatus {
	if errors.Is(err, context.DeadlineExceeded) {
		return ClaudeConnectionStatus{State: "check_failed", Reason: "check_timeout"}
	}
	if err != nil {
		return ClaudeConnectionStatus{State: "check_failed", Reason: "runtime_failed"}
	}
	var response struct {
		Outcome string `json:"outcome"`
	}
	if len(output) > 4096 || json.Unmarshal(output, &response) != nil {
		return ClaudeConnectionStatus{State: "check_failed", Reason: "invalid_check_response"}
	}
	return claudeCheckOutcome(response.Outcome)
}

func claudeCheckOutcome(outcome string) ClaudeConnectionStatus {
	switch outcome {
	case "success":
		return ClaudeConnectionStatus{State: "verified", Reason: "provider_accepted"}
	case "authentication_failed":
		return ClaudeConnectionStatus{State: "reconnect_required", Reason: "provider_authentication_failed"}
	case "rate_limited", "check_timeout", "token_replaced", "network_error", "provider_error", "invalid_response", "cli_unavailable":
		return ClaudeConnectionStatus{State: "check_failed", Reason: outcome}
	default:
		return ClaudeConnectionStatus{State: "check_failed", Reason: "invalid_check_response"}
	}
}

func applyClaudeCheckResult(c *claudeConnection, check claudeCheck, result ClaudeConnectionStatus, now time.Time) {
	if !c.sameToken(check.Revision) {
		return
	}
	if result.Reason == "token_replaced" && c.Revision != check.Revision {
		result.Reason = claudeSettingsChanged
	}
	if result.Reason == "provider_authentication_failed" {
		c.RejectedRevision = c.Revision
	}
	if c.RejectedRevision != c.Revision && c.Health.Reason != "provider_authentication_failed" {
		c.Health = result
	} else {
		c.Health = ClaudeConnectionStatus{State: "reconnect_required", Reason: "provider_authentication_failed", Revision: c.Revision, CheckedAt: &now}
	}
}
