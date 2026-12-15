package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) ToolUnitRetentionCandidates(ctx context.Context, after string, before time.Time) ([]tools.ToolUnitJob, error) {
	filter := bson.M{"_id": bson.M{"$gt": after}, "$or": bson.A{
		bson.M{"stage": tools.UnitRetiring},
		bson.M{"status": bson.M{"$ne": tools.ArtifactBuilding}, "updated_at": bson.M{"$lt": before}},
		bson.M{"status": tools.ArtifactBuilding, "lease_until": bson.M{"$lt": before}},
	}}
	cursor, err := s.toolUnits().Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(tools.ToolUnitRetentionPageSize).
		SetProjection(bson.M{"frozen": 0}))
	if err != nil {
		return nil, err
	}
	var jobs []tools.ToolUnitJob
	err = cursor.All(ctx, &jobs)
	return jobs, err
}

func (s *Store) BeginToolUnitRetirement(ctx context.Context, job tools.ToolUnitJob, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if err := s.checkRetentionTopology(ctx); err != nil {
		return false, err
	}
	if job.Stage == tools.UnitRetiring {
		return true, nil
	}
	// Read after the candidate's take sequence. A new session or login first
	// writes its root, then confirms the exact unit through that same sequence.
	for _, read := range []struct {
		collection string
		filter     bson.M
	}{
		{EnvironmentProfilesCollection, bson.M{"active": true, "$or": bson.A{
			bson.M{"unit_desired.composition.keys": job.Key}, bson.M{"unit_ready.composition.keys": job.Key}}}},
		{SessionsCollection, bson.M{"status": bson.M{"$ne": string(session.StateDeleted)}, "environment.composition.units.queue_key": job.Key}},
		{CredentialsCollection, bson.M{"image_binding.unit.queue_key": job.Key}},
	} {
		count, err := s.retentionCollection(read.collection).CountDocuments(ctx, read.filter, options.Count().SetLimit(1))
		if err != nil || count != 0 {
			return false, err
		}
	}
	filter := bson.M{"_id": job.Key, "generation": job.Generation, "status": job.Status, "stage": job.Stage, "updated_at": job.UpdatedAt}
	if job.TakeSeq == 0 {
		filter["$or"] = bson.A{bson.M{"take_seq": 0}, bson.M{"take_seq": bson.M{"$exists": false}}}
	} else {
		filter["take_seq"] = job.TakeSeq
	}
	result, err := s.toolUnits().UpdateOne(ctx, filter, bson.M{"$set": bson.M{
		"stage": tools.UnitRetiring, "status": tools.ArtifactFailed, "updated_at": now,
	}, "$unset": clearUnitClaim()})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) CompleteToolUnitRetirement(ctx context.Context, job tools.ToolUnitJob) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.toolUnits().DeleteOne(ctx, bson.M{"_id": job.Key, "generation": job.Generation, "stage": tools.UnitRetiring})
	return err
}
