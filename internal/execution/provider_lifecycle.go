package execution

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Provider mutations share one manager fence and lock with cancellation. Every
// writer reloads durable state; stale process observations cannot spend budget.
func (s *Service) saveProvider(ctx context.Context, r Record, to State, fields map[string]any) (Record, error) {
	if err := s.writeProvider(ctx, r, to, fields, nil); err != nil {
		return Record{}, err
	}
	return s.repository.ExecutionByID(ctx, r.ID)
}

func (s *Service) writeProvider(ctx context.Context, r Record, to State, fields map[string]any, confirmed func()) error {
	fields["provider"] = r.Provider
	ok, err := s.updateExecutionWithConfirmation(ctx, r.ID, r.Status, to, fields, confirmed)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("provider execution changed concurrently")
	}
	return nil
}
func (s *Service) providerLog(ctx context.Context, action string, r Record) {
	p := r.Provider
	next := ""
	if p.NextAttemptAt != nil {
		next = p.NextAttemptAt.UTC().Format(time.RFC3339Nano)
	}
	conversation, model, effort := "", "", ""
	if r.Agent != nil {
		conversation, model, effort = r.Agent.ConversationID, r.Agent.Model, r.Agent.Effort
	}
	s.logger.InfoContext(ctx, action, "event", action, "execution_id", r.ID, "sandbox_id", r.SessionID, "conversation_id", conversation, "thread_id", p.ThreadID, "model", model, "effort", effort, "attempt", p.Attempt, "next_attempt_at", next, "remaining_budget", len(capacityDelays)-p.Attempt, "reason_code", string(p.ReasonCode), "provider_code", p.ProviderCode, "diagnostic_message", p.DiagnosticMessage, "diagnostic_bytes", p.DiagnosticBytes, "diagnostic_truncated", p.DiagnosticTruncated)
}
func (s *Service) submitProviderAttempt(ctx context.Context, sandbox session.Record, r Record) (Record, error) {
	release := s.lockProvider(r.ID)
	defer release()
	current, err := s.readProviderLocked(ctx, r.ID)
	if err != nil {
		return Record{}, err
	}
	return s.submitProviderAttemptLocked(ctx, sandbox, current)
}
func (s *Service) submitProviderAttemptLocked(ctx context.Context, sandbox session.Record, r Record) (Record, error) {
	ctx, release := s.guardMutation(ctx)
	defer release()
	if err := s.checkMutation(); err != nil {
		return r, err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting {
		return r, nil
	}
	if r.Status == StateCanceling {
		return s.cancelProviderProcess(ctx, sandbox, r)
	}
	if r.DeadlineAt != nil && !r.DeadlineAt.After(s.now()) {
		r, err := s.saveProvider(ctx, r, StateCanceling, map[string]any{"cancel_requested_at": s.now().UTC(), "reason": string(providerReasonDeadlineExceeded)})
		if err != nil {
			return r, err
		}
		return s.cancelProviderProcess(ctx, sandbox, r)
	}
	argv, env, err := providerLaunch(r)
	if err != nil {
		return s.endProvider(ctx, r, providerOutcome{status: StateFailed, reason: providerReasonRecoveryRequired, phase: providerPhaseExhausted})
	}
	process := providerProcess(r)
	request := map[string]any{"type": "execution.start", "request_id": appRuntime.NewRequestID("provider-start"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": process.ID, "spec_fingerprint": providerFingerprint(r), "argv": argv, "working_dir": r.WorkingDir, "environment": env}
	if r.DeadlineAt != nil {
		request["deadline_at"], request["accepted_at"], request["policy_revision"] = r.DeadlineAt, r.AcceptedAt, r.PolicyRevision
	}
	var response agentExecutionResponse
	runtime := s.runtime.(appRuntime.AgentRuntime)
	if err = appRuntime.CallAgent(ctx, runtime, sandbox.RuntimeIdentity(), request, &response); err != nil {
		var rejected *appRuntime.AgentError
		if errors.As(err, &rejected) && confirmedPreAcceptanceRejection(rejected) {
			return s.endProvider(ctx, r, providerOutcome{status: StateFailed, reason: providerReasonStartRejected, phase: providerPhaseExhausted, failure: rejected.Error()})
		}
		return r, err // unknown ACK: same attempt ID and fingerprint on redelivery
	}
	if response.Execution.ID != process.ID || response.Execution.RuntimeIncarnation != sandbox.RuntimeIncarnation {
		return r, errors.New("provider process identity mismatch")
	}
	fields := map[string]any{"runtime_incarnation": sandbox.RuntimeIncarnation}
	if response.Execution.StartedAt != nil && r.StartedAt == nil {
		fields["started_at"] = response.Execution.StartedAt
	}
	// Even an immediate process exit is not the logical outcome until its JSONL
	// and output barrier have been observed by the lifecycle owner.
	started, err := s.saveProvider(ctx, r, StateRunning, fields)
	if err == nil && r.Provider.Attempt > 0 {
		_ = s.refreshAgentActivity(ctx, sandbox)
	}
	return started, err
}

// providerOutcome is a decided provider transition: its status, reason and
// phase, plus the runtime failure text when the runtime itself explained the
// end. Reconciliation and the terminal projection decide it; endProvider and
// finishProviderAttempt write it.
type providerOutcome struct {
	status  State
	reason  ProviderReason
	phase   ProviderPhase
	failure string
}

// providerRetryEvent names the provider recovery event for a phase.
func providerRetryEvent(phase ProviderPhase) string {
	return "provider_retry_" + string(phase)
}
func (s *Service) endProvider(ctx context.Context, r Record, outcome providerOutcome) (Record, error) {
	r.Provider = cloneProvider(r.Provider)
	r.Provider.Phase = outcome.phase
	r.Provider.NextAttemptAt = nil
	fields := map[string]any{"reason": string(outcome.reason), "finished_at": s.now().UTC(), "output_complete": true, "resource_state": "drained"}
	if outcome.failure != "" {
		fields["failure"] = outcome.failure
	}
	ended, err := s.saveProvider(ctx, r, outcome.status, fields)
	if err == nil && r.Provider.Attempt > 0 || err == nil && r.Provider.ReasonCode == providerReasonCapacity {
		s.providerLog(ctx, providerRetryEvent(outcome.phase), ended)
	}
	return ended, err
}
func (s *Service) cancelProvider(ctx context.Context, r Record) error {
	release := s.lockProvider(r.ID)
	defer release()
	current, err := s.readProviderLocked(ctx, r.ID)
	if err != nil {
		return err
	}
	r = current
	if r.Status.Terminal() {
		return nil
	}
	if r.Status == StateRetryWaiting || r.Status == StateQueued {
		_, err = s.endProvider(ctx, r, providerOutcome{status: StateCanceled, reason: providerReasonUserRequested, phase: providerPhaseCanceled})
		if err == nil {
			s.recordProviderStopRequest(r, s.now().UTC())
		}
		return err
	}
	if r.Status != StateCanceling {
		now := s.now().UTC()
		r.Provider = cloneProvider(r.Provider)
		r.Provider.NextAttemptAt = nil
		r.Provider.Phase = providerPhaseCanceled
		r, err = s.saveProvider(ctx, r, StateCanceling, map[string]any{"cancel_requested_at": now})
		if err != nil {
			return err
		}
		s.recordProviderStopRequest(r, now)
	}
	sandbox, err := s.sessions.Get(ctx, r.OwnerID, r.SessionID)
	if err != nil {
		return err
	}
	// The terminal projection reports provider_retry_canceled once, and only
	// for an attempt that was itself a retry.
	_, err = s.cancelProviderProcess(ctx, sandbox, r)
	if err != nil {
		s.requestRecovery()
	}
	return err
}
func (s *Service) recordProviderStopRequest(r Record, now time.Time) {
	s.audit.Record(observability.Event{Action: "execution_stop_requested", SandboxID: r.SessionID, ResourceType: "execution", ResourceID: r.ID, RuntimeIncarnation: r.RuntimeIncarnation, OccurredAt: now, Reason: string(providerReasonUserRequested), Outcome: "persisted", Liveness: &observability.LivenessEvidence{Authority: "execution_service", DeadlineAt: r.DeadlineAt}})
}
func (s *Service) cancelProviderProcess(ctx context.Context, sandbox session.Record, r Record) (Record, error) {
	ctx, release := s.guardMutation(ctx)
	defer release()
	if err := s.checkMutation(); err != nil {
		return r, err
	}
	process := providerProcess(r)
	request := map[string]any{"type": "execution.cancel", "request_id": appRuntime.NewRequestID("provider-cancel"), "runtime_incarnation": r.RuntimeIncarnation, "execution_id": process.ID, "operation_id": "cancel-" + process.ID, "spec_fingerprint": providerFingerprint(r)}
	var response agentExecutionResponse
	err := appRuntime.CallAgent(ctx, s.runtime.(appRuntime.AgentRuntime), sandbox.RuntimeIdentity(), request, &response)
	return r, err
}
