package tools

import (
	"context"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

type artifactWork struct {
	operation, worker string
	owner             *Worker
	artifact          Artifact
	started           time.Time
	// reason is an already sanitized failure description (SafeFailureReason).
	reason string
}

func (w *Worker) artifactOperation(operation string, a Artifact) *artifactWork {
	return &artifactWork{operation: operation, worker: w.id, owner: w, artifact: a, started: time.Now()}
}

func (o *artifactWork) failure(err error) error {
	if o == nil || err == nil {
		return err
	}
	a := o.artifact
	attrs := []slog.Attr{slog.String("worker_id", o.worker), slog.Bool("artifact_selected", a.BuildKey != "")}
	if a.BuildKey != "" {
		attrs = append(attrs, slog.String("artifact_key", diagnostics.ID(a.BuildKey)), slog.String("tool", diagnostics.ID(a.Tool)), slog.String("version", diagnostics.ID(a.Version)), slog.Int64("artifact_generation", a.Generation), slog.Int64("attempt", a.ExecutionAttempts), slog.String("claimant", diagnostics.ID(a.Claimant)))
	}
	if a.LeaseExpiresAt != nil {
		attrs = append(attrs, slog.Time("lease_expires_at", *a.LeaseExpiresAt))
	}
	if a.NextAttemptAt != nil {
		attrs = append(attrs, slog.Time("next_attempt_at", *a.NextAttemptAt))
	}
	if a.Attempt != nil {
		attrs = append(attrs, slog.String("materialization_attempt_id", diagnostics.ID(a.Attempt.ID)), slog.String("engine_id", diagnostics.ID(a.Attempt.EngineID)))
	}
	if o.reason != "" {
		attrs = append(attrs, slog.String("failure_message", o.reason))
	}
	attrs = append(attrs, o.maintenanceAttrs()...)
	return diagnostics.At(o.operation, o.operation+"_failed", o.started, err, attrs...)
}

func (o *artifactWork) complete(ctx context.Context, err error) error {
	if o == nil {
		return err
	}
	wrapped := o.failure(err)
	key := o.category() + ":" + o.artifact.BuildKey
	signature := "recovered"
	if wrapped != nil {
		signature = diagnostics.ErrorSignature(wrapped)
	}
	emit, count, previous := o.owner.diagnosticsWindow.Allow(key, signature)
	if !emit || (err == nil && (previous == "" || previous == "recovered")) {
		return wrapped
	}
	attrs := []slog.Attr{slog.String("event", "tool_worker_operation"), slog.String("worker_id", o.worker), slog.String("operation", o.operation), slog.Bool("artifact_selected", o.artifact.BuildKey != ""), slog.String("artifact_key", diagnostics.ID(o.artifact.BuildKey)), slog.Uint64("suppressed_count", count), slog.Int64("duration_ms", time.Since(o.started).Milliseconds())}
	if err != nil {
		attrs = append(attrs, slog.String("outcome", "failed"), slog.String("next_action", "poll_worker_queue"), slog.String("retry_owner", "repository"), slog.Int64("poll_interval_ms", o.owner.config.PollEvery.Milliseconds()))
		attrs = append(attrs, diagnostics.ErrorAttrs(wrapped)...)
		slog.LogAttrs(ctx, slog.LevelWarn, "tool artifact attempt failed", attrs...)
	} else {
		attrs = append(attrs, slog.String("outcome", "recovered"))
		attrs = append(attrs, o.maintenanceAttrs()...)
		slog.LogAttrs(ctx, slog.LevelInfo, "Tool worker operation recovered", attrs...)
	}
	return wrapped
}

func (e *ClassifiedError) DiagnosticReasonCode() string { return e.Code }
