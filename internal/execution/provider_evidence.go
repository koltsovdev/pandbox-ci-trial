package execution

import (
	"context"
	"errors"
	"reflect"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

var errProviderEvidence = errors.New("provider evidence is inconsistent")

func permanentProviderEvidenceError(err error) bool {
	var stream *StreamError
	return errors.Is(err, errProviderEvidence) || errors.As(err, &stream) && !stream.Retryable
}

// Invalid protocol evidence must survive reconnect and manager restart. It can
// never authorize another attempt; runtime terminal/output/drain proof still
// governs completion, cancellation and reservation release.
func (s *Service) invalidateProviderEvidence(ctx context.Context, observed Record) error {
	release := s.lockProvider(observed.ID)
	defer release()
	r, err := s.readProviderLocked(ctx, observed.ID)
	if err != nil {
		return err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting || r.Provider.Attempt != observed.Provider.Attempt {
		return nil
	}
	r.Provider = cloneProvider(r.Provider)
	r.Provider.EvidenceInvalid = true
	r.Provider.ReasonCode = ""
	r.Provider.NextAttemptAt = nil
	_, err = s.saveProvider(ctx, r, r.Status, map[string]any{})
	return err
}

// Inspection replaces journal replay when the evidence is unusable or when the
// attempt's terminal boundary is already projected and only drain remains.
// An unchanged process is not projected again for the same durable status,
// unless pending output still needs its budget.
func (s *Service) inspectProviderProcess(ctx context.Context, sandbox session.Record, r Record, observation *providerObservation) error {
	process := providerProcess(r)
	request := map[string]any{"type": "execution.inspect", "request_id": appRuntime.NewRequestID("provider-inspect"), "runtime_incarnation": r.RuntimeIncarnation, "execution_id": process.ID}
	var response agentExecutionResponse
	if err := appRuntime.CallAgent(ctx, s.runtime.(appRuntime.AgentRuntime), sandbox.RuntimeIdentity(), request, &response); err != nil {
		return err
	}
	remote := response.Execution
	if last := observation.inspected; last != nil && remote.OutputPendingBytes == 0 && observation.inspectedStatus == r.Status && reflect.DeepEqual(*last, remote) {
		return nil
	}
	if err := s.projectProviderProgress(ctx, r, remote, true); err != nil {
		return err
	}
	observation.inspected, observation.inspectedStatus = &remote, r.Status
	return nil
}

func (s *Service) expireProviderAttempt(ctx context.Context, observed Record) (Record, error) {
	release := s.lockProvider(observed.ID)
	defer release()
	r, err := s.readProviderLocked(ctx, observed.ID)
	if err != nil {
		return observed, err
	}
	if r.Status.Terminal() || r.Status == StateRetryWaiting || r.Status == StateCanceling {
		return r, nil
	}
	return s.saveProvider(ctx, r, StateCanceling, map[string]any{"cancel_requested_at": s.now().UTC(), "reason": string(providerReasonDeadlineExceeded)})
}
