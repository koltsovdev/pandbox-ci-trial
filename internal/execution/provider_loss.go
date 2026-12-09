package execution

import "context"

func (s *Service) providerProcessMissing(ctx context.Context, observed Record) error {
	release := s.lockProvider(observed.ID)
	defer release()
	r, err := s.readProviderLocked(ctx, observed.ID)
	if err != nil {
		return err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting || r.Provider.Attempt != observed.Provider.Attempt {
		return nil
	}
	if r.Status == StateDispatching || r.Status == StateQueued {
		return nil
	}
	if r.Status == StateCanceling {
		// A canceling attempt the runtime does not know never started, so it
		// owns no process or output, as on the generic path.
		_, err = s.endProvider(ctx, r, canceledOutcome(r, providerReasonCanceledBeforeDispatch))
		return err
	}
	r.Provider = cloneProvider(r.Provider)
	r.Provider.Phase = providerPhaseExhausted
	r.Provider.NextAttemptAt = nil
	fields := lostSourceFields("execution_not_found", "runtime process history is unavailable", s.now().UTC())
	fields["resource_state"] = "unknown"
	_, err = s.saveProvider(ctx, r, StateLost, fields)
	return err
}

// canceledOutcome ends a canceling execution: canceled for the given reason,
// unless the cancellation was its expired deadline.
func canceledOutcome(r Record, reason ProviderReason) providerOutcome {
	if r.Reason == string(providerReasonDeadlineExceeded) {
		return providerDeadlineOutcome
	}
	return providerOutcome{status: StateCanceled, reason: reason, phase: providerPhaseCanceled}
}

var providerDeadlineOutcome = providerOutcome{status: StateFailed, reason: providerReasonDeadlineExceeded, phase: providerPhaseExhausted}
