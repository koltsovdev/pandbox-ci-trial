package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const claudeWindowIndex = "owner_model_claude_window"
const maxSafeWindow int64 = 1<<53 - 1

var _ execution.ClaudeWindowSource = (*Store)(nil)

func claudeWindowEvidenceFilter() bson.M {
	return bson.M{"agent.kind": agents.Claude, "claude_context.model": bson.M{"$gt": ""},
		"claude_context.window": bson.M{"$gt": 0}}
}

func claudeWindowFilter(owner, model string) bson.M {
	filter := claudeWindowEvidenceFilter()
	filter["owner_id"], filter["agent.model"] = owner, model
	filter["claude_context.window"] = bson.M{"$gt": 0, "$lte": maxSafeWindow}
	return filter
}

// LatestClaudeWindow crosses sandbox boundaries, but never owners or models.
// A partial index skips executions without a known provider model and window.
func (s *Store) LatestClaudeWindow(ctx context.Context, owner, model string) (*execution.ClaudeWindow, error) {
	var record execution.Record
	err := s.database.Collection(ExecutionsCollection).FindOne(ctx, claudeWindowFilter(owner, model),
		options.FindOne().SetHint(claudeWindowIndex).
			SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).
			SetProjection(bson.M{"claude_context.model": 1, "claude_context.window": 1})).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &execution.ClaudeWindow{Model: record.ClaudeContext.Model, Window: *record.ClaudeContext.Window}, nil
}
