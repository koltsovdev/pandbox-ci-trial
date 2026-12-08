package telegram

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

const pollFailureLogInterval = time.Minute

// The cause is already sanitized by the client. Keep typed refusals and
// Retry-After available to the poll loop.
type pollRequestFailure struct {
	diagnosis ConfigureFailure
	cause     error
}

func (e pollRequestFailure) Error() string { return errUnconfirmed.Error() }
func (e pollRequestFailure) Unwrap() error { return e.cause }

// pollHealth is owned by the single getUpdates loop.
type pollHealth struct {
	failures        int
	lastLog         time.Time
	reportedFailure bool
}

func (w *worker) updates(ctx context.Context, offset int64, limit, timeout int) ([]update, error) {
	updates, err := w.client.updates(ctx, offset, limit, timeout)
	if ctx.Err() != nil {
		return updates, err
	}
	now := time.Now()
	health := &w.pollHealth
	logger := w.service.deps.Logger
	if err == nil {
		w.lastUsed.Store(now.UnixMilli())
		w.ready.Store(true)
		if health.reportedFailure {
			logger.Info("Telegram update polling recovered", "event", "telegram_poll_recovered", "failed_attempts", health.failures)
		}
		health.failures = 0
		health.reportedFailure = false
		return updates, nil
	}
	w.ready.Store(false)
	health.failures++
	if health.lastLog.IsZero() || now.Sub(health.lastLog) >= pollFailureLogInterval {
		health.lastLog = now
		health.reportedFailure = true
		attrs := []slog.Attr{
			slog.String("event", "telegram_poll_failed"),
			slog.Int("failed_attempts", health.failures),
		}
		attrs = append(attrs, pollFailureAttrs(err)...)
		logger.LogAttrs(ctx, slog.LevelWarn, "Telegram update polling failed", attrs...)
	}
	return nil, err
}

func pollFailureAttrs(err error) []slog.Attr {
	var failure pollRequestFailure
	if errors.As(err, &failure) {
		info := failure.diagnosis
		attrs := []slog.Attr{slog.String("error_class", info.Class)}
		if info.UpstreamStatus != 0 {
			attrs = append(attrs, slog.Int("upstream_status", info.UpstreamStatus))
		}
		if info.trace != nil {
			attrs = append(attrs, slog.String("failure_phase", info.trace.failurePhase(info.UpstreamStatus)))
		}
		return attrs
	}
	var refusal apiRefusal
	if errors.As(err, &refusal) && refusal.code >= http.StatusBadRequest && refusal.code < http.StatusInternalServerError {
		return []slog.Attr{slog.String("error_class", "refused"), slog.Int("upstream_status", refusal.code)}
	}
	return []slog.Attr{slog.String("error_class", "polling_failure")}
}

func (w *worker) logPollStopped(err error) {
	attrs := append([]slog.Attr{slog.String("event", "telegram_poll_stopped")}, pollFailureAttrs(err)...)
	w.service.deps.Logger.LogAttrs(context.WithoutCancel(w.ctx), slog.LevelWarn, "Telegram poller stopped", attrs...)
}
