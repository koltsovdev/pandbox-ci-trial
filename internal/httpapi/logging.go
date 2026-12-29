package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
)

type loggerContextKey struct{}

func requestLogging(logger *slog.Logger, next http.Handler) http.Handler {
	return requestLoggingWithMetrics(logger, nil, next)
}

func requestLoggingWithMetrics(logger *slog.Logger, metrics feedopen.Sink, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, 12)
		_, _ = rand.Read(raw)
		requestID := hex.EncodeToString(raw)
		requestLogger := logger.With("request_id", requestID, "method", safeHTTPMethod(r.Method), "route_category", safeHTTPRoute(r.URL.Path, r.Method))
		w.Header().Set("X-Request-ID", requestID)
		r = r.WithContext(diagnostics.WithRequestID(context.WithValue(r.Context(), loggerContextKey{}, requestLogger), requestID))
		observeConnectionHTTP(requestLogger, w, r, next, metrics)
	})
}

func observeRepositoryRequests(r *http.Request, route string) *http.Request {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return r
	}
	authKind := requestAuthKind(r.Context())
	if authKind != authBrowser && authKind != authService && authKind != authMobile {
		authKind = "unknown"
	}
	ctx := gitlab.WithRepositoryRequestObserver(r.Context(), func(event gitlab.RepositoryRequestEvent) {
		attributes := []any{"auth_kind", authKind, "repository_route", route,
			"stage", event.Stage, "operation", event.Operation, "has_search", event.HasSearch, "page", event.Page, "per_page", event.PerPage, "in_flight", event.InFlight}
		if event.Stage == "credential_complete" {
			attributes = append(attributes, "duration_ms", milliseconds(event.Duration), "outcome", event.Outcome)
		}
		if event.Stage == "complete" {
			attributes = append(attributes, "duration_ms", milliseconds(event.Duration), "outcome", event.Outcome, "connection_reused", event.Reused)
			if event.Status != 0 {
				attributes = append(attributes, "upstream_status", event.Status)
			}
			if event.TimeoutAt != "" {
				attributes = append(attributes, "timeout_phase", event.TimeoutAt)
			}
			attributes = appendDuration(attributes, "dns_ms", event.DNS)
			attributes = appendDuration(attributes, "connect_ms", event.Connect)
			attributes = appendDuration(attributes, "tls_ms", event.TLS)
			attributes = appendDuration(attributes, "request_written_ms", event.Write)
			attributes = appendDuration(attributes, "first_byte_ms", event.FirstByte)
			attributes = appendDuration(attributes, "body_read_ms", event.ReadBody)
		}
		message := "GitLab repository credentials"
		if event.Stage == "start" || event.Stage == "complete" {
			message = "GitLab repository upstream"
		}
		logger.Info(message, attributes...)
	})
	return r.WithContext(ctx)
}

func appendDuration(attributes []any, name string, duration *time.Duration) []any {
	if duration == nil {
		return attributes
	}
	return append(attributes, name, milliseconds(*duration))
}

func milliseconds(duration time.Duration) float64 { return float64(duration.Microseconds()) / 1000 }

func logRequestError(r *http.Request, operation string, err error) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok || err == nil {
		return
	}
	attrs := []slog.Attr{slog.String("event", "api_operation_failed"), slog.String("operation", diagnostics.ID(strings.ReplaceAll(operation, " ", "_"))), slog.String("outcome", "failed")}
	if strings.HasPrefix(r.URL.Path, "/v1/sessions/") {
		attrs = append(attrs, slog.String("sandbox_id", safeResourceID(r.PathValue("id"))))
	}
	attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
	var agent *appRuntime.AgentError
	if errors.As(err, &agent) {
		attrs = append(attrs, slog.String("reason_code", diagnostics.ID(agent.Code)), slog.Bool("retryable", agent.Retryable))
	}
	logger.LogAttrs(r.Context(), slog.LevelError, "API operation failed", attrs...)
}
