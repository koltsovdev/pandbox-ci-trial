package execution

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/session"
)

func providerRuntimeLost(r Record, sandbox session.Record) bool {
	return (r.RuntimeIncarnation != "" && r.RuntimeIncarnation != sandbox.RuntimeIncarnation) || sandbox.ProcessesStopped()
}

// Called under the provider owner lock, including lifecycle-controller recovery.
// A delayed generic loss observation cannot retire a replacement attempt's owner.
func (s *Service) loseProviderRuntime(ctx context.Context, r Record, sandbox session.Record) error {
	reason := providerReasonContainerStopped
	if r.RuntimeIncarnation != "" && r.RuntimeIncarnation != sandbox.RuntimeIncarnation {
		reason = providerReasonRuntimeLost
	}
	retried := providerRetried(r.Provider)
	r.Provider = cloneProvider(r.Provider)
	r.Provider.NextAttemptAt = nil
	r.Provider.Phase = providerPhaseLost
	now := s.now().UTC()
	fields := lostSourceFields(string(reason), "sandbox runtime is no longer available", now)
	if _, err := s.saveProvider(ctx, r, StateLost, fields); err != nil {
		return err
	}
	s.recordLoss(r, string(reason), now)
	if retried {
		s.providerLog(ctx, providerRetryEvent(providerPhaseLost), r)
	}
	s.finishAgentOwnership(r.ID)
	return nil
}

// Provider retry events belong to executions with a scheduled or started retry.
func providerRetried(p *ProviderState) bool {
	return p.Attempt > 0 || p.NextAttemptAt != nil
}

// A close ends a durable wait only once it is committed past inspection. An
// accepted or inspecting close can still be rejected and reopen the Sandbox;
// readiness, not this check, holds the wait until then.
func providerSessionClosing(sandbox session.Record) bool {
	if sandbox.Status == session.StateDeleting || sandbox.Status == session.StateDeleted {
		return true
	}
	d := sandbox.Lifecycle.Delete
	return d != nil && (d.Step == session.StepDeleteResources || d.Step == session.StepConfirmDeleted)
}
