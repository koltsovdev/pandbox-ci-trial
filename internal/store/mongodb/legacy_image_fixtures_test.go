//go:build integration

package mongodb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// claimLegacyImageFixture seeds a claim that the previous Worker could have
// left behind. Only the production recovery entry point can claim it again.
func (s *Store) claimLegacyImageFixture(ctx context.Context, worker string, lease time.Duration) (tools.Artifact, bool, error) {
	now := time.Now().UTC()
	filter := artifactClaimCandidates(now)
	collection := s.database.Collection(ToolArtifactsCollection)
	var row tools.Artifact
	err := collection.FindOne(ctx, filter, options.FindOne().SetSort(bson.D{{Key: "priority", Value: -1}, {Key: "created_at", Value: 1}})).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	filter["_id"], filter["generation"], filter["status"] = row.BuildKey, row.Generation, row.Status
	set := bson.M{"status": tools.ArtifactBuilding, "stage": "claimed", "claimant": worker, "lease_expires_at": now.Add(lease), "updated_at": now}
	if row.Status == tools.ArtifactQueued && row.Generation == 0 {
		set["cycle_started_at"], set["cycle_deadline"] = now, now.Add(tools.ArtifactCycleBudget)
	}
	err = collection.FindOneAndUpdate(ctx, filter, bson.M{"$set": set, "$inc": bson.M{"generation": 1},
		"$unset": bson.M{"next_attempt_at": ""}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&row)
	return row, err == nil, err
}

func freezeLegacyImageFixture(t *testing.T, ctx context.Context, store *Store, key string, input []byte, digest string) {
	t.Helper()
	result, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx,
		bson.M{"_id": key, "status": tools.ArtifactQueued, "build_input": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"build_input": input, "build_input_digest": digest, "stage": "waiting_for_builder"}})
	if err != nil || result.ModifiedCount != 1 {
		t.Fatalf("seed predecessor's frozen input: %v %v", result, err)
	}
}
