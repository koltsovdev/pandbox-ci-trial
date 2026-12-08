package tools

import (
	"log/slog"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

func (o *artifactWork) category() string {
	for _, category := range []string{"cleanup", "capability", "verification"} {
		if strings.Contains(o.operation, category) {
			return category
		}
	}
	return "artifact"
}

func scheduleAttrs(name string, at *time.Time) []slog.Attr {
	if at == nil {
		return nil
	}
	return []slog.Attr{slog.Time(name, *at)}
}

func (o *artifactWork) maintenanceAttrs() []slog.Attr {
	a := o.artifact
	switch o.category() {
	case "capability":
		attrs := []slog.Attr{slog.String("capability_claimant", diagnostics.ID(a.CapabilityRetryClaimant)), slog.Int64("capability_generation", a.CapabilityRetryGeneration), slog.Int64("capability_retry_attempts", a.CapabilityRetryAttempts), slog.Int64("capability_attempt", a.CapabilityRetryAttempts+1)}
		attrs = append(attrs, scheduleAttrs("capability_lease_expires_at", a.CapabilityRetryLeaseExpiresAt)...)
		return append(attrs, scheduleAttrs("capability_next_attempt_at", a.CapabilityRetryNextAttemptAt)...)
	case "verification":
		attrs := []slog.Attr{slog.Int64("verification_revision", a.VerificationRevision), slog.Int64("verification_attempt", a.VerificationAttempts)}
		return append(attrs, scheduleAttrs("verification_next_attempt_at", a.VerificationNextAttemptAt)...)
	case "cleanup":
		return append([]slog.Attr{slog.Int64("cleanup_attempts", a.CleanupAttempts), slog.Int64("cleanup_attempt", a.CleanupAttempts+1)}, scheduleAttrs("cleanup_next_attempt_at", a.CleanupNextAttemptAt)...)
	}
	return nil
}
