package execution

import (
	"context"
	"encoding/base64"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	providerReconnectDelay = time.Second
	providerDrainPollMin   = time.Second
	providerDrainPollMax   = 10 * time.Second
)

// providerObservation is one monitor's position in the current attempt's
// journal. Reconnects resume at the last projected cursor with the same parser
// state; once the terminal boundary is projected, a process that still owns
// descendants is inspected with a bounded backoff instead of replayed.
type providerObservation struct {
	attempt         int
	after           uint64
	parser          codexProviderParser
	terminal        bool
	inspected       *agentExecution
	inspectedStatus State
}

func (o *providerObservation) follow(attempt int) {
	if o.attempt != attempt {
		*o = providerObservation{attempt: attempt}
	}
}

func (s *Service) monitorProvider(ctx context.Context, sandbox session.Record, r Record, active *activeExecution) {
	defer func() {
		if ctx.Err() == nil {
			activityCtx, cancel := context.WithTimeout(s.mutationCtx, providerActivityRefreshTimeout)
			_ = s.refreshAgentActivity(activityCtx, sandbox)
			cancel()
		}
		s.mu.Lock()
		s.completeAgentOwnershipLocked(r.ID, active)
		s.mu.Unlock()
		s.requestRecovery()
	}()
	observation := &providerObservation{attempt: -1}
	drainPoll := providerDrainPollMin
	for ctx.Err() == nil {
		delay := providerReconnectDelay
		current, err := s.repository.ExecutionByID(ctx, r.ID)
		if err == nil && (current.Status.Terminal() || current.Status == StateRetryWaiting) {
			s.confirmObservedProviderCompletion(current)
			return
		}
		if err == nil {
			r = current
			if r.DeadlineAt != nil && !r.DeadlineAt.After(s.now()) && r.Status != StateCanceling {
				current, expireErr := s.expireProviderAttempt(ctx, r)
				if expireErr != nil {
					err = expireErr
				} else {
					r = current
				}
			}
			if err == nil && r.Status == StateQueued {
				_, err = s.dispatchAgent(ctx, sandbox, r, time.Duration(r.TimeoutSeconds)*time.Second)
				if err == nil {
					continue
				}
			} else if err == nil && r.Status == StateDispatching {
				_, err = s.submitProviderAttempt(ctx, sandbox, r)
			} else if err == nil && r.Status == StateCanceling {
				_, err = s.cancelProviderProcess(ctx, sandbox, r)
			}
			if err == nil {
				observation.follow(r.Provider.Attempt)
				switch {
				case r.Provider.EvidenceInvalid:
					err = s.inspectProviderProcess(ctx, sandbox, r, observation)
				case observation.terminal:
					err = s.inspectProviderProcess(ctx, sandbox, r, observation)
					delay, drainPoll = drainPoll, min(2*drainPoll, providerDrainPollMax)
				default:
					err = s.observeProviderConnection(ctx, sandbox, r, observation)
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if permanentProviderEvidenceError(err) && !r.Provider.EvidenceInvalid {
			if invalidErr := s.invalidateProviderEvidence(ctx, r); invalidErr == nil {
				continue
			}
		}
		if appRuntime.IsAgentError(err, "execution_not_found") {
			if lossErr := s.providerProcessMissing(ctx, r); lossErr == nil {
				continue
			}
		}
		if err != nil {
			s.logger.WarnContext(ctx, "provider_monitor_reconnecting", "execution_id", r.ID, "attempt", r.Provider.Attempt)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
func (s *Service) observeProviderConnection(ctx context.Context, sandbox session.Record, r Record, observation *providerObservation) error {
	bridge, err := s.runtime.(appRuntime.AgentRuntime).OpenAgent(ctx, sandbox.RuntimeIdentity())
	if err != nil {
		return err
	}
	defer bridge.Close()
	parser := &observation.parser
	process := providerProcess(r)
	diagnostic := func(thread string, d *providerDiagnostic) error {
		return s.observeProviderDiagnostic(ctx, r, thread, d)
	}
	return readAgentStream(ctx, bridge, process, &observation.after, func(f StreamFrame) error {
		if f.Gap != nil {
			parser.pending = ""
			parser.discard = true
		}
		if f.Output != nil {
			defer s.notifyProviderChange(r.ID)
		}
		if f.Output != nil && f.Output.Stream == "stdout" {
			data := []byte(f.Output.Data)
			if f.Output.Encoding == "base64" {
				var err error
				data, err = base64.StdEncoding.DecodeString(f.Output.Data)
				if err != nil {
					return errProviderEvidence
				}
			}
			// A failed chunk is delivered again from the unchanged cursor.
			saved := *parser
			if err := parser.feed(data, false, diagnostic); err != nil {
				*parser = saved
				return err
			}
		}
		if f.remote != nil && f.Kind == "state" {
			return s.projectProviderProgress(ctx, r, *f.remote, false)
		}
		if f.Kind == "terminal" && f.remote != nil {
			// The cursor is already past the final chunk: keep its unterminated
			// line until the diagnostic is saved so the next connection retries it.
			saved := *parser
			if err := parser.feed(nil, true, diagnostic); err != nil {
				*parser = saved
				return err
			}
			if err := s.projectProviderProgress(ctx, r, *f.remote, true); err != nil {
				return err
			}
			observation.terminal = true
		}
		return nil
	})
}
func (s *Service) observeProviderDiagnostic(ctx context.Context, observed Record, thread string, d *providerDiagnostic) error {
	release := s.lockProvider(observed.ID)
	defer release()
	r, err := s.readProviderLocked(ctx, observed.ID)
	if err != nil {
		return err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting || r.Provider.Attempt != observed.Provider.Attempt {
		return nil
	}
	p := cloneProvider(r.Provider)
	if thread != "" {
		if p.ThreadID != "" && p.ThreadID != thread {
			return errProviderEvidence
		}
		p.ThreadID = thread
	}
	changed := p.ThreadID != r.Provider.ThreadID
	if d != nil {
		text, truncated := cleanProviderDiagnostic(d.message, r.Environment)
		truncated = truncated || d.truncated
		received := max(len(d.message), d.bytes)
		code, _ := cleanProviderDiagnostic(d.code, r.Environment)
		if !validProviderCode.MatchString(code) {
			code = ""
		}
		var reason ProviderReason
		if !d.truncated && capacityDiagnostic(d.message) {
			reason = providerReasonCapacity
		}
		changed = changed || p.DiagnosticMessage != text || p.DiagnosticBytes != received || p.ProviderCode != code || p.DiagnosticTruncated != truncated || p.ReasonCode != reason
		changed = changed || p.DiagnosticAttempt != p.Attempt
		p.DiagnosticAttempt = p.Attempt
		p.ProviderCode = code
		p.DiagnosticMessage, p.DiagnosticBytes, p.DiagnosticTruncated, p.ReasonCode = text, received, truncated, reason
	}
	if !changed {
		return nil
	}
	r.Provider = p
	r, err = s.saveProvider(ctx, r, r.Status, map[string]any{})
	if err == nil && d != nil {
		s.providerLog(ctx, "provider_failure_observed", r)
		if p.ReasonCode != "" {
			s.providerLog(ctx, "provider_failure_classified", r)
		}
	}
	return err
}
