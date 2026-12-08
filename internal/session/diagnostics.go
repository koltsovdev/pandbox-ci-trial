package session

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

// Preserve an origin annotation; add a precise fallback for older boundaries.
func operationFailure(step string, started time.Time, err error) error {
	var origin *diagnostics.OperationError
	if err == nil || errors.As(err, &origin) {
		return err
	}
	return diagnostics.At(step, step+"_failed", started, err)
}

type sandboxOperation struct {
	ID, Step string
	Started  time.Time
	Err      error
	Retry    bool
}

// sandboxDiagnostics owns the production sink and its bounded coalescing window.
type sandboxDiagnostics struct {
	logger *slog.Logger
	window *diagnostics.Window
}

func (d sandboxDiagnostics) record(ctx context.Context, record Record, operation sandboxOperation) {
	logger, window := d.logger, d.window
	operationID, step, started, err, retry := operation.ID, operation.Step, operation.Started, operation.Err, operation.Retry

	if logger == nil {
		return
	}
	if operationID == "" {
		operationID = record.Lifecycle.Provision.OperationID
	}
	signature := "recovered"
	if err != nil {
		signature = step + ":" + diagnostics.ErrorSignature(err)
	}
	emit, suppressed, previous := window.Allow(record.ID+":"+operationID, signature)
	if !emit || (err == nil && (previous == "" || previous == "recovered")) {
		return
	}
	duration := time.Since(started)
	var origin *diagnostics.OperationError
	if errors.As(err, &origin) && origin.Duration > duration {
		duration = origin.Duration
	}
	attrs := []slog.Attr{
		slog.String("event", "sandbox_operation"), slog.String("sandbox_id", diagnostics.ID(record.ID)),
		slog.String("container_id", diagnostics.ID(record.ContainerID)), slog.String("operation_id", diagnostics.ID(operationID)),
		slog.String("request_id", diagnostics.ID(diagnostics.RequestID(ctx))), slog.String("stage", step),
		slog.Int64("duration_ms", duration.Milliseconds()), slog.Uint64("suppressed_count", suppressed),
		slog.Bool("retry_scheduled", retry), slog.Int("attempt", record.Lifecycle.Retry.Attempts+1),
		slog.Int64("manager_generation", record.Lifecycle.OwnerGeneration),
	}
	if retry && record.Lifecycle.NextAttemptAt != nil {
		attrs = append(attrs, slog.Time("next_attempt_at", *record.Lifecycle.NextAttemptAt))
	}
	level, outcome := slog.LevelInfo, "recovered"
	if err != nil {
		level, outcome = slog.LevelWarn, "failed"
		attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
		if origin != nil {
			attrs = append(attrs, slog.String("reason_code", diagnostics.ID(origin.Reason)))
		}
	}
	attrs = append(attrs, slog.String("outcome", outcome))
	logger.LogAttrs(ctx, level, "Sandbox operation", attrs...)
}
