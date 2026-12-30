package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Store) preparationArtifacts(ctx context.Context) ([]tools.Artifact, error) {
	cursor, err := s.database.Collection(ToolArtifactsCollection).Find(ctx, bson.M{"$or": bson.A{
		bson.M{"status": tools.ArtifactBuilding, "attempt.dispatched": true},
		bson.M{"status": tools.ArtifactReady, "verification_requested": true},
	}})
	if err != nil {
		return nil, err
	}
	var artifacts []tools.Artifact
	if err := cursor.All(ctx, &artifacts); err != nil {
		return nil, err
	}
	return artifacts, nil
}

func addPreparationArtifact(result *tools.PreparationStatus, a tools.Artifact, now time.Time) {
	if a.Status == tools.ArtifactBuilding {
		if a.Tool == "codex" && a.Stage == "freezing_inputs" && a.ExecutionAttempts == 0 && a.Attempt == nil {
			return // The source step is projected independently of build capacity.
		}
		// Pre-upgrade claims still consume a slot even without a pool reservation.
		result.ActiveCount++
		job := tools.PreparationSlot{OperationID: a.BuildKey, WorkerID: a.Claimant, BuildKey: a.BuildKey, Generation: a.Generation, Kind: "build", Stage: a.Stage, StartedAt: a.UpdatedAt}
		if a.LeaseExpiresAt != nil {
			job.LeaseUntil = *a.LeaseExpiresAt
		}
		result.Jobs = append(result.Jobs, job)
		return
	}
	item := tools.PreparationQueueItem{BuildKey: a.BuildKey, Kind: "check", Stage: "verifying",
		State: "queued", RetryAt: a.VerificationNextAttemptAt}
	if item.RetryAt != nil && now.Before(*item.RetryAt) {
		item.State = "retry"
	}
	addPreparationWait(result, item)
}

func addPreparationWait(result *tools.PreparationStatus, item tools.PreparationQueueItem) {
	result.Queue.Items = append(result.Queue.Items, item)
	switch item.State {
	case "retry":
		result.RetryCount++
	case "blocked":
		result.BlockedCount++
	case "queued":
		result.QueuedCount++
	}
}
