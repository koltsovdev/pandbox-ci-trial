package mongodb

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) UpdateSessionTitle(ctx context.Context, owner, id, title string) (session.Record, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, err
	}
	collection := s.lifecycleCollection()
	filter := bson.M{
		"_id": id, "owner_id": owner, "launch_mode": session.LaunchHeadless,
		"status":                   bson.M{"$in": bson.A{session.StateProvisioning, session.StateReady, session.StateRunning, session.StateFailed, session.StateIncompatible}},
		"lifecycle.pending_delete": bson.M{"$exists": false}, "lifecycle.delete": bson.M{"$exists": false},
	}
	var record session.Record
	err := collection.FindOneAndUpdate(ctx, filter, bson.M{
		"$set": bson.M{"title": title}, "$inc": bson.M{"view_revision": 1},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&record)
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return record, err
	}
	err = collection.FindOne(ctx, bson.M{"_id": id, "owner_id": owner},
		options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return session.Record{}, session.ErrNotFound
	case err != nil:
		return session.Record{}, err
	default:
		return session.Record{}, session.ErrInvalidInput
	}
}

func selectionRevisionFilter(expected int64) bson.M {
	if expected == 0 {
		return bson.M{"$or": bson.A{bson.M{"agent_selection_revision": 0}, bson.M{"agent_selection_revision": bson.M{"$exists": false}}}}
	}
	return bson.M{"agent_selection_revision": expected}
}

func (s *Store) UpdateSessionAgentSelection(ctx context.Context, ownerID, id string, value session.AgentSelection, expected int64, now time.Time) (session.Record, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, err
	}
	if !value.Valid() || expected < 0 || expected == math.MaxInt64 {
		return session.Record{}, session.ErrInvalidInput
	}
	base := bson.M{"_id": id, "owner_id": ownerID, "status": bson.M{"$nin": bson.A{session.StateDeleted, session.StateDeleting}}, "lifecycle.pending_delete": bson.M{"$exists": false}, "lifecycle.delete": bson.M{"$exists": false}}
	filter := selectionRevisionFilter(expected)
	for key, entry := range base {
		filter[key] = entry
	}
	// An unchanged value succeeds only against the caller's current revision.
	noOp := bson.M{}
	for key, entry := range filter {
		noOp[key] = entry
	}
	noOp["agent_selection"] = value
	var record session.Record
	err := s.lifecycleCollection().FindOne(ctx, noOp).Decode(&record)
	if err == nil {
		return record, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return session.Record{}, err
	}
	err = s.lifecycleCollection().FindOneAndUpdate(ctx, filter, bson.M{
		"$set":   bson.M{"agent_selection": value, "agent_selection_update_base": expected, "updated_at": now},
		"$inc":   bson.M{"agent_selection_revision": 1, "view_revision": 1},
		"$unset": bson.M{"recap": ""},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&record)
	if err == nil {
		return record, nil
	}
	writeErr := err
	// Read-back checks only this accepted selection transition. Concurrent
	// lifecycle/activity writes do not invalidate a committed acknowledgement.
	readErr := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": id, "owner_id": ownerID}).Decode(&record)
	if errors.Is(readErr, mongo.ErrNoDocuments) {
		return session.Record{}, session.ErrNotFound
	}
	if readErr != nil {
		return session.Record{}, errors.Join(writeErr, readErr)
	}
	closing := record.Status == session.StateDeleted || record.Status == session.StateDeleting || record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil
	if !closing && record.AgentSelection != nil && *record.AgentSelection == value && record.AgentSelectionRevision == expected+1 && record.AgentSelectionUpdateBase != nil && *record.AgentSelectionUpdateBase == expected {
		return record, nil
	}
	if !errors.Is(writeErr, mongo.ErrNoDocuments) {
		return session.Record{}, writeErr
	}
	return record, session.ErrSelectionConflict
}

// RecentRepositories pages distinct successful repository uses, including
// deleted tombstones. Failed/infra-only sessions do not supply history.
func (s *Store) RecentRepositories(ctx context.Context, ownerID string, after *session.RecentRepository, limit int) ([]session.RecentRepository, error) {
	if limit < 1 || limit > 100 {
		return nil, session.ErrInvalidInput
	}
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"owner_id": ownerID, "exclude_from_recent_repositories": bson.M{"$ne": true}, "repository_id": bson.M{"$type": "string", "$ne": ""}, "first_work_ready_at": bson.M{"$type": "date"}}}},
		{{Key: "$sort", Value: bson.D{{Key: "repository_id", Value: 1}, {Key: "first_work_ready_at", Value: -1}}}},
		{{Key: "$group", Value: bson.M{"_id": "$repository_id", "first_work_ready_at": bson.M{"$first": "$first_work_ready_at"}}}},
	}
	if after != nil {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{"$or": bson.A{
			bson.M{"first_work_ready_at": bson.M{"$lt": after.FirstWorkReadyAt}},
			bson.M{"first_work_ready_at": after.FirstWorkReadyAt, "_id": bson.M{"$gt": after.RepositoryID}},
		}}}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{{Key: "first_work_ready_at", Value: -1}, {Key: "_id", Value: 1}}}}, bson.D{{Key: "$limit", Value: int64(limit)}})
	cursor, err := s.lifecycleCollection().Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []session.RecentRepository
	err = cursor.All(ctx, &records)
	return records, err
}

func activeExecutionUpdate(count int, now time.Time) mongo.Pipeline {
	changed := bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$active_executions", 0}}, count}}
	revision := bson.M{"$ifNull": bson.A{"$view_revision", 0}}
	return mongo.Pipeline{{{Key: "$set", Value: bson.M{
		"active_executions": count,
		"view_revision":     bson.M{"$cond": bson.A{changed, bson.M{"$add": bson.A{revision, 1}}, revision}},
		"updated_at":        bson.M{"$cond": bson.A{changed, now, "$updated_at"}},
	}}}}
}
