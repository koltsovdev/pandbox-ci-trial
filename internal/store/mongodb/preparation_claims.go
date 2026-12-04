package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) preparationClaims(ctx context.Context, slots []tools.PreparationSlot, now time.Time) (preparationClaims, error) {
	var result preparationClaims
	filter := bson.M{"status": tools.ArtifactBuilding}
	var buildKeys []string
	for _, slot := range slots {
		if slot.Kind == "build" && slot.BuildKey != "" {
			buildKeys = append(buildKeys, slot.BuildKey)
		}
	}
	if len(buildKeys) != 0 {
		// Preserve dispatched work tracked by a slot during dependency backoff
		// and pending cleanup.
		tracked := bson.M{"_id": bson.M{"$in": buildKeys}, "attempt.dispatched": true, "$or": bson.A{
			bson.M{"status": tools.ArtifactQueued},
			bson.M{"status": tools.ArtifactFailed, "cleanup_pending": true},
		}}
		filter = bson.M{"$or": bson.A{filter, tracked}}
	}
	fields := options.Find().SetProjection(bson.M{"generation": 1, "lease_expires_at": 1, "attempt": 1, "stage": 1, "claimant": 1})
	cursor, err := s.database.Collection(ToolArtifactsCollection).Find(ctx, filter, fields)
	if err != nil {
		return result, err
	}
	if err := cursor.All(ctx, &result.artifacts); err != nil {
		return result, err
	}
	result.profiles, err = s.preparationProfileClaims(ctx, now)
	return result, err
}

func (s *Store) preparationProfileClaims(ctx context.Context, now time.Time) ([]environment.Profile, error) {
	cursor, err := s.database.Collection(EnvironmentProfilesCollection).Find(ctx, bson.M{"active": true, "work.phase": "running", "work.lease_until": bson.M{"$gt": now}, "work.deadline": bson.M{"$gt": now}})
	if err != nil {
		return nil, err
	}
	var profiles []environment.Profile
	if err := cursor.All(ctx, &profiles); err != nil {
		return nil, err
	}
	return profiles, nil
}

func (s *Store) savePreparationSlots(ctx context.Context, pool preparationPool, slots []tools.PreparationSlot) (bool, error) {
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "preparation_revision": pool.Revision}, bson.M{"$set": bson.M{"preparation_slots": slots}, "$inc": bson.M{"preparation_revision": int64(1)}})
	if err != nil {
		return false, err
	}
	return result.MatchedCount != 0, nil
}
