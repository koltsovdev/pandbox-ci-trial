package tools

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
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
	// ServiceImages lists the live Worker's service image observations, one
	// per digest. Downloads run outside the preparation slots and never
	// change the counts above.
	ServiceImages []environment.ServiceImageStatus `json:"service_images,omitempty"`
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
	// ProfileIDs are the active profiles that wait for the build, for a
	// device. A browser reads them from the profiles themselves.
	ProfileIDs []string `json:"-"`
}

// PreparationProfiles names the profiles that wait for each build, in the
// order of profiles. An archived profile waits for none.
func PreparationProfiles(profiles []environment.Profile) map[string][]string {
	waiting := map[string][]string{}
	for _, profile := range profiles {
		if profile.ArchivedAt != nil {
			continue
		}
		var keys []string
		if target := profile.DesiredComposition(); target != nil {
			keys = slices.Clone(target.Composition.Keys)
		}
		if profile.Desired != nil && profile.Desired.WorkspaceBuildKey != "" {
			keys = append(keys, profile.Desired.WorkspaceBuildKey)
		}
		slices.Sort(keys)
		for _, key := range slices.Compact(keys) {
			waiting[key] = append(waiting[key], profile.ID)
		}
	}
	return waiting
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
	RecoveryAttempt *MaterializationAttempt `bson:"-" json:"-"`
	// Present only when replacing a previous heartbeat owner's live claim.
	RecoveryClaimant string    `bson:"-" json:"-"`
	RecoveryLease    time.Time `bson:"-" json:"-"`
}

type PreparationWorkerRepository interface {
	ObservePreparationCapacity(context.Context) error
	AcquirePreparationSlot(context.Context, string, time.Duration) (PreparationSlot, bool, error)
	UpdatePreparationSlot(context.Context, PreparationSlot) error
	ReleasePreparationSlot(context.Context, PreparationSlot) error
}

type preparationSlotKey struct{}

func PreparationReservation(ctx context.Context) PreparationSlot {
	if slot, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot); slot != nil {
		return *slot
	}
	return PreparationSlot{}
}

func PreparationRecoveryTarget(ctx context.Context) PreparationSlot {
	s, _ := ctx.Value(preparationSlotKey{}).(*PreparationSlot)
	if s != nil && s.Recovery && s.Kind == "build" {
		return *s
	}
	return PreparationSlot{}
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
	ctx, release := holdPreparationSlot(ctx, repository, slot)
	return ctx, release, true, nil
}

func holdPreparationSlot(ctx context.Context, repository PreparationWorkerRepository, slot PreparationSlot) (context.Context, func()) {
	ctx = context.WithValue(ctx, preparationSlotKey{}, &slot)
	release := func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err := repository.ReleasePreparationSlot(cleanup, slot); err != nil {
			slog.Warn("Preparation slot release unconfirmed", "event", "preparation_slot_release", "operation_id", slot.OperationID, "worker_id", slot.WorkerID, "artifact_key", slot.BuildKey, "configured_concurrency", PreparationConcurrency, "error", err)
		}
	}
	return ctx, release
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
	slot.BuildKey, slot.Kind, slot.Stage, slot.Generation, slot.ProfileID = a.BuildKey, kind, stage, a.Generation, ""
	// A bound reservation must cover the claim it protects.
	if a.LeaseExpiresAt != nil && slot.LeaseUntil.Before(a.LeaseExpiresAt.Add(time.Second)) {
		slot.LeaseUntil = a.LeaseExpiresAt.Add(time.Second)
	}
	return repository.UpdatePreparationSlot(ctx, *slot)
}

func (w *Worker) cleanupRecoveredArtifact(ctx context.Context, a Artifact) error {
	if !a.CleanupPending {
		return nil
	}
	repository, ok := w.repository.(artifactCleanupRepository)
	if !ok {
		return errors.New("artifact cleanup repository unavailable")
	}
	if _, ok := w.builder.(artifactResourceCleaner); !ok {
		return errors.New("artifact cleaner unavailable")
	}
	w.cleanupMu.Lock()
	defer w.cleanupMu.Unlock()
	// Retain kind=build: an unconfirmed remote materialization must keep its
	// capacity reservation even while we try to finish ownership-safe cleanup.
	if err := w.preparationStage(ctx, a, "build", "recovering"); err != nil {
		return err
	}
	if !cleanupDue(a, w.now()) {
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		// Recheck the Solve while the alias backoff owns this attempt. That
		// backoff needs no build slot once the Solve has stopped.
		if observer, ok := w.builder.(interface {
			managedAttemptStopped(context.Context, Artifact) bool
		}); ok && observer.managedAttemptStopped(bounded, a) {
			return w.retireStoppedManagedBuild(ctx, a)
		}
		return nil
	}
	return w.executeArtifactCleanup(ctx, a, repository)
}
