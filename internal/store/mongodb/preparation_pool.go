package mongodb

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"log/slog"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	preparationObservationCASAttempts   = 10
	preparationReservationCASAttempts   = 20
	uncertainBuildReservationGrace      = 5 * time.Second
	defaultLegacyPreparationConcurrency = 2
	maxLegacyPreparationConcurrency     = 5
)

type preparationPool struct {
	Effective          int                     `bson:"preparation_effective_concurrency"`
	ConfiguredRevision int64                   `bson:"preparation_configured_revision"`
	EffectiveRevision  int64                   `bson:"preparation_effective_revision"`
	Revision           int64                   `bson:"preparation_revision"`
	AppliedAt          time.Time               `bson:"preparation_applied_at"`
	Slots              []tools.PreparationSlot `bson:"preparation_slots"`
}

func (s *Store) ensurePreparationPool(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$setOnInsert": bson.M{"instance_id": "pending", "configuration_fingerprint": strings.Repeat("0", 64), "status": "blocked", "heartbeat_at": time.Unix(0, 0), "requested_revision": int64(0), "completed_revision": int64(0), "target_build_keys": bson.A{}, "updated_at": time.Now().UTC()}}, options.UpdateOne().SetUpsert(true))
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return err
	}
	_, err = s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_configured_revision": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"preparation_concurrency": defaultLegacyPreparationConcurrency, "preparation_effective_concurrency": 0, "preparation_configured_revision": int64(1), "preparation_effective_revision": int64(0), "preparation_revision": int64(1), "preparation_slots": bson.A{}}})
	return err
}
func (s *Store) readPreparationPool(ctx context.Context) (preparationPool, error) {
	var p preparationPool
	err := s.database.Collection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = nil
	}
	if p.ConfiguredRevision == 0 {
		p.ConfiguredRevision = 1
	}
	if p.Slots == nil {
		p.Slots = []tools.PreparationSlot{}
	}
	return p, err
}

// ObservePreparationCapacity records progress of the build loop separately
// from the worker heartbeat. The stored limit is retained for older binaries.
func (s *Store) ObservePreparationCapacity(ctx context.Context) error {
	if err := s.ensurePreparationPool(ctx); err != nil {
		return err
	}
	for range preparationObservationCASAttempts {
		p, err := s.readPreparationPool(ctx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		set := bson.M{"preparation_effective_concurrency": tools.PreparationConcurrency, "preparation_effective_revision": p.ConfiguredRevision, "preparation_applied_at": now}
		update := bson.M{"$set": set}
		changed := p.EffectiveRevision != p.ConfiguredRevision || p.Effective != tools.PreparationConcurrency
		if changed {
			update["$inc"] = bson.M{"preparation_revision": int64(1)}
		}
		result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_revision": p.Revision}, update)
		if err != nil {
			return err
		}
		if result.MatchedCount == 0 {
			continue
		}
		return nil
	}
	return errors.New("preparation capacity observation could not be confirmed")
}

func (s *Store) UpdatePreparationSlot(ctx context.Context, slot tools.PreparationSlot) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_slots": bson.M{"$elemMatch": bson.M{"operation_id": slot.OperationID, "worker_id": slot.WorkerID, "lease_until": bson.M{"$gt": time.Now().UTC()}}}}, bson.M{"$set": bson.M{"preparation_slots.$": slot}, "$inc": bson.M{"preparation_revision": int64(1)}})
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return tools.ErrWorkerOwnership
	}
	attributes := []any{"event", "preparation_stage", "operation_id", slot.OperationID, "worker_id", slot.WorkerID, "artifact_key", slot.BuildKey, "artifact_generation", slot.Generation, "profile_id", slot.ProfileID, "stage", slot.Stage, "configured_concurrency", tools.PreparationConcurrency}
	if state, err := s.PreparationStatus(ctx); err == nil {
		attributes = append(attributes, "active_count", state.ActiveCount, "queued_count", state.QueuedCount, "effective_concurrency", state.EffectiveConcurrency, "configured_revision", state.ConfiguredRevision, "effective_revision", state.EffectiveRevision)
	}
	slog.Info("Preparation stage changed", attributes...)
	return nil
}

func (s *Store) ReleasePreparationSlot(ctx context.Context, slot tools.PreparationSlot) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	// An uncertain remote Solve is still work. Keep its capacity reservation and
	// let the next dispatch recover the same attempt, never a different artifact.
	if slot.Kind == "build" && slot.BuildKey != "" {
		a, err := s.Artifact(ctx, slot.BuildKey)
		if err != nil {
			return err
		}
		if a.Attempt != nil && a.Attempt.Dispatched && !a.Attempt.Finished && a.Attempt.Candidate == nil && (a.Status != tools.ArtifactFailed || a.CleanupPending) {
			slot.Stage = "recovering"
			slot.LeaseUntil = time.Now().UTC().Add(uncertainBuildReservationGrace)
			if a.Status == tools.ArtifactBuilding && a.LeaseExpiresAt != nil && slot.LeaseUntil.Before(*a.LeaseExpiresAt) {
				slot.LeaseUntil = a.LeaseExpiresAt.Add(time.Second)
			}
			// This is release by the exact operation, including after its deadline.
			saved, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_slots.operation_id": slot.OperationID}, bson.M{"$set": bson.M{"preparation_slots.$": slot}, "$inc": bson.M{"preparation_revision": int64(1)}})
			if err == nil && saved.MatchedCount > 0 {
				traceSlotRelease(ctx, slot, "retained_recovery")
			}
			return err
		}
		if a.Status == tools.ArtifactBuilding && a.Claimant == slot.WorkerID && a.Generation == slot.Generation {
			_, err = s.RecordArtifactFailure(ctx, a.BuildKey, a.Claimant, a.Generation, tools.Failure{Class: tools.FailureInfrastructure, Code: "builder_interrupted", Stage: a.Stage, Message: "Preparation was interrupted before publication.", OccurredAt: time.Now().UTC(), Generation: a.Generation})
			if err != nil {
				return err
			}
		}
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_slots.operation_id": slot.OperationID}, bson.M{"$pull": bson.M{"preparation_slots": bson.M{"operation_id": slot.OperationID, "worker_id": slot.WorkerID}}, "$inc": bson.M{"preparation_revision": int64(1)}})
	if err == nil && result.MatchedCount > 0 {
		traceSlotRelease(ctx, slot, "")
	}
	if err == nil && result.MatchedCount > 0 && slot.Kind != "dispatch" {
		slog.Info("Preparation slot released", "event", "preparation_slot_release", "operation_id", slot.OperationID, "worker_id", slot.WorkerID, "artifact_key", slot.BuildKey, "stage", slot.Stage, "configured_concurrency", tools.PreparationConcurrency)
	}
	return err
}

// Builder/materializer canaries use one installation-owned alias, so their
// *probe* is serialized globally while ordinary independent artifacts run in
// parallel. A stale probe cannot release a replacement's lease.
func (s *Store) AcquirePreparationProbe(ctx context.Context, worker string, lease time.Duration) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	now := time.Now().UTC()
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "$or": bson.A{bson.M{"preparation_probe_until": bson.M{"$exists": false}}, bson.M{"preparation_probe_until": bson.M{"$lte": now}}}}, bson.M{"$set": bson.M{"preparation_probe_worker": worker, "preparation_probe_until": now.Add(lease)}})
	return err == nil && result.MatchedCount == 1, err
}
func (s *Store) ReleasePreparationProbe(ctx context.Context, worker string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_probe_worker": worker}, bson.M{"$unset": bson.M{"preparation_probe_worker": "", "preparation_probe_until": ""}})
	return err
}

func traceSlotRelease(ctx context.Context, slot tools.PreparationSlot, outcome string) {
	preparetrace.Record(ctx, preparetrace.Event{Event: "release", Operation: slot.OperationID, Kind: slot.Kind, HolderStage: slot.Stage,
		HolderProfile: slot.ProfileID, BuildKey: slot.BuildKey, StartedMS: slot.StartedAt.UnixMilli(), LeaseMS: slot.LeaseUntil.UnixMilli(), HolderOutcome: outcome})
}
