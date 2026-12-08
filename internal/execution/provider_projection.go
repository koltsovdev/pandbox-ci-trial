package execution

import (
	"context"
	"time"
)

const providerCompletionCheckTimeout = 5 * time.Second

// providerCompletion belongs to the current reservation of one attempt. All
// release paths remove the marker before the same logical ID can reserve again.
type providerCompletion struct {
	executionID string
	processID   string
	attempt     int
	status      State
}

func (c *providerCompletion) matches(r Record) bool {
	return c != nil && r.ID == c.executionID && r.Status == c.status && r.Provider != nil &&
		r.Provider.Attempt == c.attempt && c.attempt < len(r.Provider.Attempts) && r.Provider.Attempts[c.attempt].ID == c.processID
}

// The caller holds the logical provider lock and has checked the attempt.
func (s *Service) trackProviderCompletion(r Record, status State) *providerCompletion {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, reserved := s.reservations[r.ID]; !reserved {
		return nil
	}
	completion := providerCompletion{executionID: r.ID, processID: providerProcess(r).ID, attempt: r.Provider.Attempt, status: status}
	if previous := s.providerCompletions[r.ID]; previous != nil && *previous == completion {
		return previous
	}
	if s.providerCompletions == nil {
		s.providerCompletions = make(map[string]*providerCompletion)
	}
	s.providerCompletions[r.ID] = &completion
	return &completion
}

func (s *Service) releaseCompletedProviderReservation(completion *providerCompletion) {
	if completion == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := completion.executionID
	if s.providerCompletions[id] != completion {
		return
	}
	if active := s.active[id]; active != nil {
		active.foregroundComplete = true
	}
	s.releaseReservationLocked(id)
}

func (s *Service) checkProviderCompletion(ctx context.Context, completion *providerCompletion) {
	record, err := s.repository.ExecutionByID(ctx, completion.executionID)
	if err == nil && completion.matches(record) {
		s.releaseCompletedProviderReservation(completion)
	}
}

func (s *Service) confirmObservedProviderCompletion(record Record) {
	s.mu.Lock()
	completion := s.providerCompletions[record.ID]
	s.mu.Unlock()
	if completion.matches(record) {
		s.releaseCompletedProviderReservation(completion)
	}
}

// projectProviderProgress projects one runtime observation of the current
// attempt. Output must be committed before resolving the logical outcome; until
// then an inspected process projects running progress exactly like a state
// frame, so readers keep receiving output while its evidence is unusable.
// Capacity recovery and unusable evidence additionally wait for descendants to
// drain before the outcome is decided.
func (s *Service) projectProviderProgress(ctx context.Context, observed Record, remote agentExecution, final bool) error {
	release := s.lockProvider(observed.ID)
	defer release()
	r, err := s.readProviderLocked(ctx, observed.ID)
	if err != nil {
		return err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting || r.Provider.Attempt != observed.Provider.Attempt {
		return nil
	}
	if !providerEvidenceMatches(r, remote) {
		return errProviderEvidence
	}
	r.Provider = cloneProvider(r.Provider)
	r.Provider.Attempts[r.Provider.Attempt].LatestCursor = remote.LatestCursor
	switch {
	case !final || !remote.Status.Terminal() || !remote.OutputComplete:
		return s.saveProviderProgress(ctx, r, remote)
	case remote.ResourceState != "drained" && (r.Provider.EvidenceInvalid || capacityConfirmed(r, remote)):
		return s.awaitProviderDrain(ctx, r, remote)
	}
	return s.finishProviderAttempt(ctx, r, remote, providerTerminalOutcome(r, remote, s.now().UTC()))
}

func providerEvidenceMatches(r Record, remote agentExecution) bool {
	if remote.ID != providerProcess(r).ID || remote.RuntimeIncarnation != r.RuntimeIncarnation {
		return false
	}
	return r.Provider.EvidenceInvalid || r.ProcessProfileID == "" || remote.ProcessProfileID == r.ProcessProfileID && remote.ProcessProfileDigest == r.ProcessProfileDigest && remote.ProcessSpecDigest != ""
}

// capacityConfirmed reports a capacity failure of the current attempt that
// authorizes a retry once its descendants drain.
func capacityConfirmed(r Record, remote agentExecution) bool {
	p := r.Provider
	return !p.EvidenceInvalid && remote.Status == StateFailed && p.ReasonCode == providerReasonCapacity && p.DiagnosticAttempt == p.Attempt && r.Status != StateCanceling
}

// providerTerminalOutcome decides the logical outcome of a terminal attempt
// whose output is committed and whose recovery evidence has drained. It
// prepares the cloned provider state (an earlier attempt's diagnostic is
// cleared, a capacity retry is scheduled) and performs no I/O.
func providerTerminalOutcome(r Record, remote agentExecution, now time.Time) providerOutcome {
	p := r.Provider
	outcome := providerOutcome{status: remote.Status, reason: ProviderReason(remote.Reason), phase: p.Phase}
	if remote.Status == StateFailed && p.DiagnosticAttempt != p.Attempt {
		p.DiagnosticMessage, p.DiagnosticBytes, p.DiagnosticTruncated, p.ReasonCode = "", 0, false, ""
		outcome.phase = providerPhaseExhausted
	}
	switch {
	case r.Status == StateCanceling:
		outcome = canceledOutcome(r, providerReasonUserRequested)
	case p.EvidenceInvalid:
		outcome = providerOutcome{status: StateFailed, reason: providerReasonRecoveryRequired, phase: providerPhaseExhausted}
	case capacityConfirmed(r, remote):
		outcome = capacityOutcome(p, now, r.DeadlineAt)
	case remote.Status == StateSucceeded && p.Attempt > 0:
		outcome.phase = providerPhaseRecovered
	}
	if outcome.status == StateFailed && outcome.reason == "" {
		outcome.reason = providerReasonProcessFailed
	}
	return outcome
}
func capacityOutcome(p *ProviderState, now time.Time, deadline *time.Time) providerOutcome {
	reason, next := capacityDecision(p, now, deadline)
	p.NextAttemptAt = next
	if next == nil {
		return providerOutcome{status: StateFailed, reason: reason, phase: providerPhaseExhausted}
	}
	return providerOutcome{status: StateRetryWaiting, reason: reason, phase: providerPhaseScheduled}
}

func (s *Service) saveProviderProgress(ctx context.Context, r Record, remote agentExecution) error {
	if _, err := s.saveProvider(ctx, r, r.Status, providerProgressFields(r, remote)); err != nil {
		return err
	}
	return s.ensureProviderOutput(ctx, r, remote)
}

// A confirmed capacity failure whose descendants still run has completed its
// foreground: it releases admission while the monitor inspects the drain.
func (s *Service) awaitProviderDrain(ctx context.Context, r Record, remote agentExecution) error {
	if _, err := s.saveProvider(ctx, r, r.Status, providerProgressFields(r, remote)); err != nil || r.Provider.EvidenceInvalid {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if active := s.active[r.ID]; active != nil {
		active.foregroundComplete = true
	}
	s.releaseReservationLocked(r.ID)
	return nil
}
func (s *Service) finishProviderAttempt(ctx context.Context, r Record, remote agentExecution, outcome providerOutcome) error {
	r.Provider.Phase = outcome.phase
	fields := providerProgressFields(r, remote)
	fields["reason"] = string(outcome.reason)
	fields["output_complete"] = outcome.status.Terminal()
	if outcome.status.Terminal() {
		addProviderEndFields(fields, remote, s.now().UTC())
	}
	completion := s.trackProviderCompletion(r, outcome.status)
	if err := s.writeProvider(ctx, r, outcome.status, fields, func() {
		s.releaseCompletedProviderReservation(completion)
	}); err != nil {
		// A lost write reply can still have committed. One read is enough
		// when available. Otherwise admission or the monitor can confirm it.
		if completion != nil {
			checkCtx, cancel := context.WithTimeout(ctx, providerCompletionCheckTimeout)
			s.checkProviderCompletion(checkCtx, completion)
			cancel()
		}
		return err
	}
	saved, err := s.repository.ExecutionByID(ctx, r.ID)
	if err != nil {
		return err
	}
	s.announceProviderOutcome(ctx, saved, outcome)
	return s.ensureProviderOutput(ctx, r, remote)
}

// announceProviderOutcome logs the recovery event and wakes the recovery paths.
func (s *Service) announceProviderOutcome(ctx context.Context, saved Record, outcome providerOutcome) {
	switch outcome.phase {
	case providerPhaseScheduled, providerPhaseExhausted, providerPhaseRecovered:
		s.providerLog(ctx, providerRetryEvent(outcome.phase), saved)
	case providerPhaseCanceled:
		if providerRetried(saved.Provider) {
			s.providerLog(ctx, providerRetryEvent(outcome.phase), saved)
		}
	}
	if outcome.status == StateRetryWaiting || outcome.status.Terminal() {
		s.requestRecovery()
	}
	if outcome.status == StateRetryWaiting {
		s.wakeProviderScheduler()
	}
}
func (s *Service) ensureProviderOutput(ctx context.Context, r Record, remote agentExecution) error {
	if s.outputBudget != nil && remote.OutputPendingBytes > 0 {
		return s.outputBudget.Ensure(ctx, r.OwnerID, r.SessionID)
	}
	return nil
}

func providerProgressFields(r Record, remote agentExecution) map[string]any {
	a := r.Provider.Attempts[r.Provider.Attempt]
	fields := map[string]any{"latest_cursor": a.Offset + remote.LatestCursor, "earliest_cursor": uint64(1), "resource_state": remote.ResourceState, "output_truncated": r.OutputTruncated || remote.OutputTruncated, "output_incomplete": r.OutputIncomplete || remote.OutputIncomplete, "output_unavailable": r.OutputUnavailable || remote.OutputUnavailable, "output_failure": remote.OutputFailure, "output_pending_bytes": remote.OutputPendingBytes, "failure": remote.Failure}
	if remote.Observation != nil {
		// Clients see the logical execution, never the attempt's process ID.
		observation := *remote.Observation
		if observation.ExecutionID != "" {
			observation.ExecutionID = r.ID
		}
		fields["observation"] = &observation
	}
	if remote.StartedAt != nil && r.StartedAt == nil {
		fields["started_at"] = *remote.StartedAt
	}
	if remote.SupervisorPID > 0 {
		fields["supervisor_pid"] = remote.SupervisorPID
	}
	if remote.PayloadPID > 0 {
		fields["payload_pid"] = remote.PayloadPID
	}
	if remote.ProcessSpecDigest != "" {
		fields["process_spec_digest"] = remote.ProcessSpecDigest
	}
	return fields
}
func addProviderEndFields(fields map[string]any, remote agentExecution, now time.Time) {
	fields["finished_at"] = now
	if remote.ExitCode != nil {
		fields["exit_code"] = *remote.ExitCode
	}
	if remote.ExitSignal != "" {
		fields["exit_signal"] = remote.ExitSignal
	}
	if remote.ResourceEndedAt != nil {
		fields["resource_ended_at"] = *remote.ResourceEndedAt
	}
}
