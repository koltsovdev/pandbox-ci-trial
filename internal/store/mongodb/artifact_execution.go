package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func artifactClaimFilter(a tools.Artifact, now time.Time) bson.M {
	return bson.M{"_id": a.BuildKey, "claimant": a.Claimant, "generation": a.Generation, "status": tools.ArtifactBuilding, "lease_expires_at": bson.M{"$gt": now}}
}

func (s *Store) StartArtifactExecution(ctx context.Context, a tools.Artifact, now time.Time) (tools.Artifact, bool, error) {
	if err := s.checkMutation(); err != nil {
		return a, false, err
	}
	filter := artifactClaimFilter(a, now)
	filter["execution_attempts"] = a.ExecutionAttempts
	filter["cycle_deadline"] = bson.M{"$gt": now}
	if a.ExecutionAttempts >= tools.ArtifactMaxAttempts {
		return a, false, nil
	}
	var updated tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOneAndUpdate(ctx, filter, bson.M{"$inc": bson.M{"execution_attempts": 1}, "$set": bson.M{"updated_at": now}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return a, false, nil
	}
	if err != nil {
		stored, readErr := s.Artifact(ctx, a.BuildKey)
		if readErr == nil && stored.Generation == a.Generation && stored.Claimant == a.Claimant && stored.ExecutionAttempts == a.ExecutionAttempts+1 && stored.Status == tools.ArtifactBuilding && stored.LeaseExpiresAt != nil && now.Before(*stored.LeaseExpiresAt) {
			return stored, true, nil
		}
	}
	return updated, err == nil, err
}

// DeferArtifactMaterialization releases only the claim. A verified drained
// attempt returns to ordinary admission on a separate preparation turn.
func (s *Store) DeferArtifactMaterialization(ctx context.Context, a tools.Artifact, drained bool, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if !a.Attempt.ResumesWithoutNewSolve() || !now.Before(a.CycleDeadline) {
		return false, nil
	}
	filter := artifactClaimFilter(a, now)
	filter["attempt.id"], filter["attempt.dispatched"] = a.Attempt.ID, true
	filter["cycle_deadline"] = a.CycleDeadline
	stage := "retry_wait"
	set := bson.M{"status": tools.ArtifactQueued, "updated_at": now, "progress.stage_started_at": now, "progress.last_progress_at": now}
	unset := bson.M{"claimant": "", "lease_expires_at": ""}
	if drained {
		if a.Attempt.BuilderContainerID == "" {
			return false, nil
		}
		filter["attempt.builder_container_id"] = a.Attempt.BuilderContainerID
		filter["attempt.finished"] = bson.M{"$ne": true}
		filter["attempt.output"], filter["attempt.candidate"] = bson.M{"$exists": false}, bson.M{"$exists": false}
		stage = "queued"
		unset["attempt"], unset["next_attempt_at"] = "", ""
	} else {
		next := now.Add(5 * time.Second)
		if next.After(a.CycleDeadline) {
			next = a.CycleDeadline
		}
		set["next_attempt_at"] = next
	}
	set["stage"], set["progress.stage"] = stage, stage
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, bson.M{
		"$set": set, "$unset": unset, "$inc": bson.M{"progress.revision": 1},
	})
	return err == nil && result.MatchedCount == 1, err
}

// RetireStoppedManagedBuild ends only the exact stopped Solve. Keep its
// attempt and cleanup schedule because the Engine may still finish importing it.
func (s *Store) RetireStoppedManagedBuild(ctx context.Context, a tools.Artifact, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if !a.Attempt.HasManagedDrainFence() {
		return false, nil
	}
	set := bson.M{"attempt.finished": true, "cleanup_failure": tools.ManagedSolveStopped}
	update := bson.M{"$set": set}
	var filter bson.M
	quietSince := now
	switch a.Status {
	case tools.ArtifactBuilding:
		filter = artifactClaimFilter(a, now)
		failure := tools.Failure{Class: tools.FailureInfrastructure, Code: tools.ManagedSolveStopped, Stage: "materializing",
			Message: "The interrupted build stopped. Its image cleanup is pending.", OccurredAt: now, Generation: a.Generation, AttemptID: a.Attempt.ID}
		history := append(append([]tools.Failure(nil), a.FailureHistory...), failure)
		set["failure_history"] = history[max(0, len(history)-5):]
		set["last_failure"], set["failure"] = failure, failure.Message
		set["status"], set["stage"], set["updated_at"] = tools.ArtifactFailed, "failed", now
		set["cleanup_pending"], set["cleanup_attempts"] = true, int64(0)
		set["progress.stage"], set["progress.stage_started_at"], set["progress.last_progress_at"] = "failed", now, now
		update["$inc"] = bson.M{"progress.revision": 1}
		update["$unset"] = bson.M{"claimant": "", "lease_expires_at": "", "next_attempt_at": "", "cleanup_blocked": "", "cleanup_blocked_at": ""}
	case tools.ArtifactFailed:
		filter = cleanupAttemptFilter(a.BuildKey, a.Generation, a.CleanupAttempts)
		if !a.UpdatedAt.IsZero() {
			quietSince = a.UpdatedAt
		}
	default:
		return false, nil
	}
	attempt := a.Attempt
	filter["attempt.id"], filter["attempt.builder_container_id"], filter["attempt.engine_id"] = attempt.ID, attempt.BuilderContainerID, attempt.EngineID
	filter["platform"], filter["attempt.locator"] = a.Platform, attempt.Locator
	filter["attempt.dispatched"], filter["attempt.finished"] = true, bson.M{"$ne": true}
	filter["attempt.output"], filter["attempt.candidate"] = bson.M{"$exists": false}, bson.M{"$exists": false}
	update["$max"] = bson.M{"cleanup_next_attempt_at": quietSince.Add(tools.ArtifactCycleBudget)}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) ConfirmManagedRecoveryAuthority(ctx context.Context, slot tools.PreparationSlot, a tools.Artifact) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if !a.Attempt.HasManagedDrainFence() || a.Status != tools.ArtifactBuilding && a.Status != tools.ArtifactFailed ||
		a.Status == tools.ArtifactBuilding && a.Claimant != slot.WorkerID {
		return tools.ErrWorkerOwnership
	}
	if err := s.confirmPreparationRecoverySlot(ctx, slot); err != nil {
		return err
	}
	now := time.Now().UTC()
	filter := artifactClaimFilter(a, now)
	if a.Status == tools.ArtifactFailed {
		filter = cleanupAttemptFilter(a.BuildKey, a.Generation, a.CleanupAttempts)
	}
	filter["attempt.id"], filter["attempt.builder_container_id"], filter["attempt.engine_id"] = a.Attempt.ID, a.Attempt.BuilderContainerID, a.Attempt.EngineID
	filter["attempt.dispatched"], filter["attempt.finished"] = true, bson.M{"$ne": true}
	filter["attempt.output"], filter["attempt.candidate"] = bson.M{"$exists": false}, bson.M{"$exists": false}
	if err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, filter).Err(); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return tools.ErrWorkerOwnership
		}
		return err
	}
	return nil
}

func (s *Store) confirmPreparationRecoverySlot(ctx context.Context, slot tools.PreparationSlot) error {
	now := time.Now().UTC()
	reservation := bson.M{"operation_id": slot.OperationID, "worker_id": slot.WorkerID, "kind": slot.Kind, "lease_until": bson.M{"$gt": now}}
	if slot.Kind == "profile" {
		reservation["profile_id"] = slot.ProfileID
	} else {
		reservation["build_key"], reservation["generation"] = slot.BuildKey, slot.Generation
	}
	filter := bson.M{"_id": tools.WorkerStateID, "instance_id": slot.WorkerID, "heartbeat_at": bson.M{"$gt": now.Add(-workerHeartbeatLease)},
		"preparation_slots": bson.M{"$elemMatch": reservation}}
	owned, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"heartbeat_at": now}})
	if err != nil {
		return err
	}
	if owned.MatchedCount != 1 {
		return tools.ErrWorkerOwnership
	}
	return nil
}
