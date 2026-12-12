package mongodb

import (
	"context"
	"log/slog"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// RetireUnusedPrewarms frees admission from unused work queued by old workers.
// The exact filter is repeated for each deletion: a claim or Retry can win.
func (s *Store) RetireUnusedPrewarms(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter := untouchedWarmQueueFilter(bson.A{"codex", "gitlab-cli"})
	collection := s.database.Collection(ToolArtifactsCollection)
	cursor, err := collection.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(config.ToolArtifactQueue))
	if err != nil {
		return err
	}
	var candidates []tools.Artifact
	if err := cursor.All(ctx, &candidates); err != nil || len(candidates) == 0 {
		return err
	}
	roots, err := s.ArtifactRetentionRoots(ctx)
	if err != nil {
		return err
	}
	retired := 0
	defer func() {
		if retired != 0 {
			slog.InfoContext(ctx, "Retired unused speculative builds from the previous Worker", "event", "preparation_retired_prewarm", "count", retired)
		}
	}()
	for _, a := range candidates {
		if _, held := roots.Holds(a); held {
			continue
		}
		deleted, err := s.retireUntouchedWarmArtifact(ctx, filter, a.BuildKey)
		if err != nil {
			return err
		}
		if deleted {
			retired++
		}
	}
	return nil
}

func untouchedWarmQueueFilter(toolIDs bson.A) bson.M {
	filter := bson.M{
		"tool": bson.M{"$in": toolIDs}, "kind": bson.M{"$in": bson.A{nil, ""}},
		"priority": bson.M{"$in": bson.A{10, 50}}, "status": tools.ArtifactQueued, "generation": int64(0),
		"stage": bson.M{"$in": bson.A{nil, "", "queued"}}, "image": bson.M{"$in": bson.A{nil, ""}},
		"local_image.image_id": bson.M{"$in": bson.A{nil, ""}},
		"execution_attempts":   int64(0), "dependency_checks": int64(0), "cleanup_pending": bson.M{"$ne": true},
	}
	for _, field := range []string{"attempt", "claimant", "lease_expires_at", "retry_receipt", "next_attempt_at",
		"cleanup_next_attempt_at", "cleanup_blocked", "last_failure", "reservation_owner", "environment", "eviction"} {
		filter[field] = bson.M{"$exists": false}
	}
	for _, field := range []string{"cleanup_attempts", "infrastructure_retries", "build_failure_count"} {
		filter[field] = bson.M{"$in": bson.A{nil, 0}}
	}
	return filter
}

func (s *Store) retireUntouchedWarmArtifact(ctx context.Context, filter bson.M, key string) (bool, error) {
	filter["_id"] = key
	result, err := s.database.Collection(ToolArtifactsCollection).DeleteOne(ctx, filter)
	return err == nil && result.DeletedCount == 1, err
}
