package diagnostics

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// ContextAttrs describes the context supplied by the operation's caller. A
// boundary that owns an inner deadline can override cancellation_source.
func ContextAttrs(ctx context.Context, started time.Time) []slog.Attr {
	attrs := []slog.Attr{}
	if deadline, ok := ctx.Deadline(); ok {
		attrs = append(attrs, slog.Int64("budget_ms", max(0, deadline.Sub(started).Milliseconds())))
	}
	source := "none"
	if errors.Is(ctx.Err(), context.Canceled) {
		source = "caller_canceled"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		source = "caller_deadline"
	}
	return append(attrs, slog.String("cancellation_source", source))
}
