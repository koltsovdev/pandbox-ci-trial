package tools

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

func (w *Worker) condition(err error, now time.Time, validity time.Duration) *WorkerCondition {
	out := &WorkerCondition{Identity: w.configurationFingerprint, Status: "ready", ObservedAt: now, ValidUntil: now.Add(validity)}
	if err != nil {
		f := classifyFailure(err, "dependency_check", Artifact{})
		out.Status = "blocked"
		out.Code = f.Code
		out.Class = f.Class
		out.Message = f.Message
	}
	return out
}
func (w *Worker) recordRegistryObservation(ctx context.Context, metadata *WorkerCondition) {
	repo, ok := w.repository.(WorkerControlRepository)
	if !ok {
		return
	}
	now := w.now().UTC()
	err := repo.RecordWorkerState(ctx, WorkerState{ID: WorkerStateID, InstanceID: w.id, ConfigurationFingerprint: w.configurationFingerprint, Status: "ready", HeartbeatAt: now, UpdatedAt: now, Metadata: metadata})
	// Worker conditions have a separate observer fence. Another live observer
	// cannot revoke this worker's independently fenced artifact claim.
	if err != nil && !errors.Is(err, ErrWorkerOwnership) {
		slog.LogAttrs(ctx, slog.LevelWarn, "Worker condition observation could not be recorded",
			diagnostics.ErrorAttrs(err)...)
	}
}
