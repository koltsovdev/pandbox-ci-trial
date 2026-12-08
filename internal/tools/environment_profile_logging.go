package tools

import (
	"context"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
)

func profileLogIdentity(profile environment.Profile, fingerprint string, artifact Artifact) []slog.Attr {
	return []slog.Attr{
		slog.String("profile_id", profile.ID),
		slog.Int64("profile_revision", profile.Revision),
		slog.String("desired_fingerprint", fingerprint),
		slog.String("artifact_key", artifact.BuildKey),
		slog.Int64("artifact_generation", artifact.Generation),
	}
}

// detail repeats safe fields of the failure, such as a verifier diagnosis.
func (w *Worker) logWorkspaceProfileFailures(ctx context.Context, artifact Artifact, failure Failure, detail []slog.Attr) {
	repository, ok := w.repository.(interface {
		VisitActiveEnvironmentProfilesByWorkspaceBuild(context.Context, string, func(environment.Profile)) error
	})
	logger := slog.Default()
	if !ok || !logger.Enabled(ctx, slog.LevelWarn) {
		return
	}
	// A failed or slow diagnostic lookup cannot change the saved build outcome.
	lookup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	err := repository.VisitActiveEnvironmentProfilesByWorkspaceBuild(lookup, artifact.BuildKey, func(p environment.Profile) {
		if p.Desired == nil || p.Desired.WorkspaceBuildKey != artifact.BuildKey {
			return
		}
		attrs := profileLogIdentity(p, p.Desired.EnvironmentFingerprint, artifact)
		attrs = append(attrs, slog.String("event", "environment_profile_artifact_attempt_failed"),
			slog.String("outcome", "failed"), slog.Int64("attempt", artifact.ExecutionAttempts),
			slog.String("stage", diagnostics.ID(failure.Stage)), slog.String("reason_code", diagnostics.ID(failure.Code)))
		attrs = append(attrs, detail...)
		logger.LogAttrs(lookup, slog.LevelWarn, "Workspace artifact attempt failed for profile", attrs...)
	})
	if err != nil {
		logger.WarnContext(ctx, "Workspace artifact profile lookup incomplete",
			"event", "environment_profile_failure_lookup_incomplete",
			"artifact_key", artifact.BuildKey, "artifact_generation", artifact.Generation, "attempt", artifact.ExecutionAttempts)
	}
}
