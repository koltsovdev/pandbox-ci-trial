package tools

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

type catalogLogProjection struct {
	claim             ComponentCatalog
	chunk             CatalogChunk
	sourceErr         error
	started, finished time.Time
	revision          int64
	nextRetryAt       *time.Time
	publication       string
}

func logCatalogAttemptStarted(claim ComponentCatalog) {
	startAttrs := []any{"event", "catalog_attempt_started", "outcome", "started", "provider", claim.Key.Source, "component_kind", claim.Key.Kind, "component_id", claim.Key.ID, "stage", "discovery", "platform", claim.Key.Platform, "native_platform", runtime.GOOS + "/" + runtime.GOARCH, "generation", claim.Refresh.Generation, "fence", claim.Refresh.Fence, "attempt", claim.Refresh.Attempts, "snapshot_revision", claim.Revision}
	if claim.Key.Kind == "tools" {
		startAttrs = append(startAttrs, "mise_version", MisePinnedVersion)
	}
	slog.Info("Component catalog attempt started", startAttrs...)
}

func catalogLogOrigin(chunk CatalogChunk, err error) (backend, stage string) {
	stage = "discovery"
	if chunk.Failure != nil && chunk.Failure.Stage != "" {
		stage = chunk.Failure.Stage
	}
	if chunk.Latest != nil {
		backend = chunk.Latest.Release.Backend
	} else if len(chunk.Releases) > 0 {
		backend = chunk.Releases[0].Backend
	}
	var miseErr *MiseCommandError
	if errors.As(err, &miseErr) && miseErr.Backend != "" {
		backend = miseErr.Backend
	}
	if miseErr != nil && miseErr.Stage != "" {
		stage = miseErr.Stage
	}

	return
}

func catalogLogOutcome(chunk CatalogChunk) (code string, status int, retryable bool, outcome string) {
	code = "partial"
	if chunk.Complete {
		code = "ok"
	}
	if chunk.Failure != nil {
		code = chunk.Failure.Code
		status = chunk.Failure.HTTPStatus
		retryable = chunk.Failure.Retryable
	}
	outcome = "succeeded"
	if chunk.Failure != nil {
		outcome = "failed"
	}

	return
}

func (p catalogLogProjection) result() {
	backend, stage := catalogLogOrigin(p.chunk, p.sourceErr)
	code, status, retryable, outcome := catalogLogOutcome(p.chunk)
	attrs := []any{"event", "catalog_attempt_result", "outcome", outcome, "provider", p.claim.Key.Source, "component_kind", p.claim.Key.Kind, "component_id", p.claim.Key.ID, "backend", backend, "stage", stage, "platform", p.claim.Key.Platform, "native_platform", runtime.GOOS + "/" + runtime.GOARCH, "generation", p.claim.Refresh.Generation, "fence", p.claim.Refresh.Fence, "attempt", p.claim.Refresh.Attempts, "snapshot_revision", p.revision, "page", p.chunk.Continuation.Page, "release_count", len(p.chunk.Releases), "http_status", status, "error_code", code, "retryable", retryable, "duration_ms", p.finished.Sub(p.started).Milliseconds(), "publication_outcome", p.publication}
	if p.claim.Key.Kind == "tools" {
		attrs = append(attrs, "mise_version", MisePinnedVersion)
	}
	if p.nextRetryAt != nil {
		attrs = append(attrs, "next_retry_at", p.nextRetryAt.UTC())
	}
	attrs = append(attrs, miseFailureLogAttrs(p.sourceErr)...)
	slog.Info("Component catalog attempt completed", attrs...)

}

func (p catalogLogProjection) publish(storeErr error, applied bool) {
	backend, _ := catalogLogOrigin(p.chunk, p.sourceErr)
	code, _, retryable, _ := catalogLogOutcome(p.chunk)
	if storeErr != nil {
		attrs := []slog.Attr{slog.String("event", "catalog_publication_unresolved"), slog.String("outcome", "unknown"), slog.String("component_kind", p.claim.Key.Kind), slog.String("component_id", p.claim.Key.ID), slog.Int64("generation", p.claim.Refresh.Generation), slog.Int64("fence", p.claim.Refresh.Fence), slog.Int64("snapshot_revision", p.revision)}
		attrs = append(attrs, diagnostics.ErrorAttrs(storeErr)...)
		slog.LogAttrs(context.Background(), slog.LevelWarn, "Component catalog publication acknowledgement unresolved", attrs...)
	} else if applied && p.chunk.Failure != nil {
		slog.Warn("Component catalog failure published", "event", "catalog_failure_published", "outcome", "failed", "component_kind", p.claim.Key.Kind, "component_id", p.claim.Key.ID, "backend", backend, "generation", p.claim.Refresh.Generation, "fence", p.claim.Refresh.Fence, "snapshot_revision", p.revision, "error_code", code, "retryable", retryable)
	} else if applied && p.chunk.Complete {
		slog.Info("Component catalog refresh completed", "event", "catalog_refresh_completed", "outcome", "succeeded", "component_kind", p.claim.Key.Kind, "component_id", p.claim.Key.ID, "backend", backend, "generation", p.claim.Refresh.Generation, "fence", p.claim.Refresh.Fence, "snapshot_revision", p.revision, "release_count", len(p.chunk.Releases), "history_limited", p.chunk.Continuation.HistoryLimited)
	}
}
