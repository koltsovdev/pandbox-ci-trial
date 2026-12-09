package execution

import (
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"time"
)

// Absolute and relative budgets are mutually exclusive. Old idempotent retries
// may carry an elapsed deadline; expiry is resolved before launch.
func validateDeadline(r CreateRequest, now time.Time) error {
	if r.Timeout < 0 || r.Timeout > 24*time.Hour {
		return ErrInvalidInput
	}
	if r.DeadlineAt == nil {
		if r.AcceptedAt != nil || r.PolicyRevision != "" {
			return ErrInvalidInput
		}
		return nil
	}
	if r.Timeout != 0 || r.DeadlineAt.IsZero() || r.DeadlineAt.After(now.Add(24*time.Hour)) {
		return ErrInvalidInput
	}
	if r.AcceptedAt != nil && (r.AcceptedAt.IsZero() || !r.DeadlineAt.After(*r.AcceptedAt) || r.DeadlineAt.Sub(*r.AcceptedAt) > 24*time.Hour) {
		return ErrInvalidInput
	}
	if len(r.PolicyRevision) > 64 {
		return ErrInvalidInput
	}
	for _, c := range r.PolicyRevision {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return ErrInvalidInput
		}
	}
	return nil
}

// Observation is not an execution state; transport freshness and progress have
// separate clocks. Missing provider boundaries cannot authorize cancellation.
type Observation = appRuntime.ExecutionObservation
