package tools

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"log/slog"
	"time"
)

// PreparationConcurrency limits each worker and the shared installation pool.
const PreparationConcurrency = 1

// PreparationStatus is the installation-wide read projection. AvailableCount is
// unknown when the worker cannot confirm capacity; active leases remain visible.
type PreparationStatus struct {
	ConfiguredConcurrency int               `json:"configured_concurrency"`
	EffectiveConcurrency  int               `json:"effective_concurrency"`
	ConfiguredRevision    int64             `json:"configured_revision"`
	EffectiveRevision     int64             `json:"effective_revision"`
	ActiveCount           int               `json:"active_count"`
	QueuedCount           int               `json:"queued_count"`
	RetryCount            int               `json:"retry_count"`
	BlockedCount          int               `json:"blocked_count"`
	AvailableCount        *int              `json:"available_count"`
	WorkerState           string            `json:"worker_state"`
	ReasonCode            string            `json:"reason_code,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Revision              int64             `json:"revision"`
	ObservedAt            time.Time         `json:"observed_at"`
	Jobs                  []PreparationSlot `json:"jobs"`
	Queue                 *PreparationQueue `json:"queue,omitempty"`
}

type PreparationQueue struct {
	Items   []PreparationQueueItem `json:"items"`
	Omitted int                    `json:"omitted"`
}

type PreparationQueueItem struct {
	BuildKey  string     `json:"build_key,omitempty"`
	ProfileID string     `json:"profile_id,omitempty"`
	Component string     `json:"component,omitempty"`
	Version   string     `json:"version,omitempty"`
	Kind      string     `json:"kind"`
	Stage     string     `json:"stage,omitempty"`
	State     string     `json:"state"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
	Position  int        `json:"position,omitempty"`
}

func (a Artifact) PreparationQueueItem() PreparationQueueItem {
	item := PreparationQueueItem{BuildKey: a.BuildKey, Kind: "tool", Stage: a.Stage, RetryAt: a.NextAttemptAt}
	if a.Kind == ArtifactWorkspaceEnvironment {
		item.Kind = ArtifactWorkspaceEnvironment
	}
	if supportedTool(a.Tool) {
		item.Component, item.Version = a.Tool, normalizeVersion(a.Version)
	}
	return item
}

// Slots fence *all* heavy work, including result verification and capability
// reprobes. They are durable so another coordinator cannot multiply the limit.
// A crashed materialization keeps its slot until its exact artifact is recovered.
type PreparationSlot struct {
	OperationID string    `bson:"operation_id" json:"operation_id"`
	WorkerID    string    `bson:"worker_id" json:"worker_id"`
	Generation  int64     `bson:"generation,omitempty" json:"generation,omitempty"`
	BuildKey    string    `bson:"build_key,omitempty" json:"build_key,omitempty"`
	ProfileID   string    `bson:"profile_id,omitempty" json:"profile_id,omitempty"`
	Kind        string    `bson:"kind" json:"kind"`
	Stage       string    `bson:"stage" json:"stage"`
	StartedAt   time.Time `bson:"started_at" json:"started_at"`
	LeaseUntil  time.Time `bson:"lease_until" json:"lease_until"`
	Recovery    bool      `bson:"-" json:"-"`
	// Present when admission relied on continuing this exact dispatched attempt.
	RecoveryAttemptID *string `bson:"-" json:"-"`
}

type PreparationWorkerRepository interface {
	ObservePreparationCapacity(context.Context) error
	AcquirePreparationSlot(context.Context, string, time.Duration) (PreparationSlot, bool, error)
	UpdatePreparationSlot(context.Context, PreparationSlot) error
	ReleasePreparationSlot(context.Context, PreparationSlot) error
}

type preparationSlotKey struct{}

func PreparationRecoveryTarget(ctx context.Context) (buildKey string, attemptID *string) {
	s, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot)
	if s != nil && s.Recovery && s.Kind == "build" {
		return s.BuildKey, s.RecoveryAttemptID
	}
	return "", nil
}

func (w *Worker) acquirePreparation(ctx context.Context) (context.Context, func(), bool, error) {
	repository, ok := w.repository.(PreparationWorkerRepository)
	if !ok {
		return ctx, func() {}, true, nil
	}
	slot, acquired, err := repository.AcquirePreparationSlot(ctx, w.id, w.config.Lease)
	if err != nil || !acquired {
		return ctx, func() {}, false, err
	}
	ctx = context.WithValue(ctx, preparationSlotKey{}, &slot)
	release := func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err := repository.ReleasePreparationSlot(cleanup, slot); err != nil {
			slog.Warn("Preparation slot release unconfirmed", "event", "preparation_slot_release", "operation_id", slot.OperationID, "worker_id", w.id, "artifact_key", slot.BuildKey, "configured_concurrency", PreparationConcurrency, "error", err)
		}
	}
	return ctx, release, true, nil
}

func (w *Worker) preparationStage(ctx context.Context, a Artifact, kind, stage string) error {
	slot, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot)
	if slot == nil {
		return nil
	}
	repository := w.repository.(PreparationWorkerRepository)
	if slot.BuildKey == "" && a.BuildKey != "" {
		slog.Info("Preparation claimed", "event", "preparation_claim", "operation_id", slot.OperationID, "worker_id", w.id, "artifact_key", a.BuildKey, "artifact_generation", a.Generation, "configured_concurrency", PreparationConcurrency, "queue_wait_ms", max(int64(0), w.now().Sub(a.CreatedAt).Milliseconds()))
	}
	slot.BuildKey, slot.Kind, slot.Stage, slot.Generation = a.BuildKey, kind, stage, a.Generation
	// The durable reservation outlives its artifact claim, including time spent
	// waiting for the serialized canary. Recovery can only reclaim expired work.
	if a.LeaseExpiresAt != nil && slot.LeaseUntil.Before(a.LeaseExpiresAt.Add(time.Second)) {
		slot.LeaseUntil = a.LeaseExpiresAt.Add(time.Second)
	}
	return repository.UpdatePreparationSlot(ctx, *slot)
}

func (w *Worker) acquireProfilePreparation(ctx context.Context, profileID, stage string) (context.Context, func(), bool, error) {
	preparetrace.Stage(ctx, stage)
	if slot, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot); slot != nil {
		slot.Stage = stage
		return ctx, func() {}, true, w.repository.(PreparationWorkerRepository).UpdatePreparationSlot(ctx, *slot)
	}
	ctx, release, acquired, err := w.acquirePreparation(ctx)
	if err != nil || !acquired {
		return ctx, release, acquired, err
	}
	slot, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot)
	if slot != nil {
		if slot.Recovery {
			preparetrace.Reason(ctx, "recovery_handed_back")
			preparetrace.Record(ctx, preparetrace.Event{Event: "acquire", Operation: slot.OperationID, Kind: slot.Kind, BuildKey: slot.BuildKey})
			release()
			return ctx, func() {}, false, nil
		}
		slot.Kind, slot.Stage, slot.ProfileID = "profile", stage, profileID
		if err := w.repository.(PreparationWorkerRepository).UpdatePreparationSlot(ctx, *slot); err != nil {
			release()
			return ctx, func() {}, false, err
		}
	}
	return ctx, release, true, nil
}

func (w *Worker) cleanupRecoveredArtifact(ctx context.Context, a Artifact) error {
	if !a.CleanupPending {
		return nil
	}
	repository, ok := w.repository.(artifactCleanupRepository)
	if !ok {
		return errors.New("artifact cleanup repository unavailable")
	}
	cleaner, ok := w.builder.(artifactResourceCleaner)
	if !ok {
		return errors.New("artifact cleaner unavailable")
	}
	w.cleanupMu.Lock()
	defer w.cleanupMu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Retain kind=build: an unconfirmed remote materialization must keep its
	// capacity reservation even while we try to finish ownership-safe cleanup.
	if err := w.preparationStage(ctx, a, "build", "recovering"); err != nil {
		return err
	}
	if !cleanupDue(a, w.now()) {
		// The retained reservation is re-dispatched every few seconds; honor
		// the persisted backoff instead of retrying Docker on each dispatch.
		return nil
	}
	if err := cleaner.CleanupArtifactResources(bounded, a); err != nil {
		_, recordErr := w.recordCleanupFailure(ctx, repository, a, err)
		return recordErr
	}
	completed, err := repository.CompleteArtifactCleanup(ctx, a.BuildKey, a.Generation)
	if err == nil && !completed {
		return errors.New("artifact cleanup state changed before completion")
	}
	return err
}

func (w *Worker) finishPreparationReconcile(ctx context.Context) error {
	if !w.reconcileMu.TryLock() {
		return nil
	}
	defer w.reconcileMu.Unlock()
	repository, ok := w.repository.(WorkerControlRepository)
	if !ok {
		return nil
	}
	state, err := repository.WorkerState(ctx)
	if err != nil || state.RequestedRevision <= state.CompletedRevision || len(state.TargetBuildKeys) != 2 {
		return err
	}
	for _, key := range state.TargetBuildKeys {
		a, err := repository.Artifact(ctx, key)
		if err != nil || a.Status != ArtifactReady {
			return err
		}
		if verifier, ok := w.builder.(ArtifactVerifier); ok {
			if err := w.preparationStage(ctx, a, "verification", "verifying"); err != nil {
				return err
			}
			preparetrace.Reason(ctx, "verification")
			bounded, stop := context.WithTimeout(ctx, ArtifactVerificationTimeout)
			err := verifier.VerifyArtifact(bounded, a)
			stop()
			if err != nil {
				return err
			}
		}
	}
	return repository.CompleteReconcile(ctx, w.id, state.RequestedRevision, state.TargetBuildKeys, w.now().UTC())
}
