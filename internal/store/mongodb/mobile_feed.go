package mongodb

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// FeedRoles reads only the identities of the one or two participants.
func (s *Store) FeedRoles(ctx context.Context, id string) ([]conversation.Role, error) {
	var conv conversation.Conversation
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"_id": id},
		options.FindOne().SetProjection(bson.M{"_id": 0, "agents.role": 1})).Decode(&conv)
	return conv.Roles(), err
}

// Closing one turn or process may affect many older starts. Read only
// their identities and the boundaries, never a window of tool outputs.
func (s *Store) FeedToolWindow(ctx context.Context, b *mobilefeed.Budget, id string, lo, hi uint64, n int) ([]mobilefeed.Event, error) {
	fields := append(feedToolProof[:len(feedToolProof):len(feedToolProof)], bson.E{Key: "agent", Value: 1}, bson.E{Key: "data.state", Value: 1})
	return s.feedFind(ctx, b, bson.D{{Key: "conversation_id", Value: id}, {Key: "seq", Value: seqRange(lo, hi)}}, bson.D{{Key: "seq", Value: -1}}, n, "conversation_seq_unique", fields)
}

func (s *Store) FeedOpenProofs(ctx context.Context, b *mobilefeed.Budget, id string, seqs []uint64) ([]mobilefeed.Event, error) {
	values := bson.A{}
	for _, seq := range seqs {
		values = append(values, int64(seq))
	}
	return s.feedFind(ctx, b, bson.D{{Key: "conversation_id", Value: id}, {Key: "seq", Value: bson.M{"$in": values}}}, nil, len(values), "conversation_seq_unique", append(feedToolProof[:len(feedToolProof):len(feedToolProof)], bson.E{Key: "agent", Value: 1}))
}

// Liveness checks never read a completed command's output.
func (s *Store) FeedHasNextTool(ctx context.Context, b *mobilefeed.Budget, id string, series mobilefeed.ToolSeries, seq, through uint64) (bool, error) {
	if seq >= through {
		return false, nil
	}
	filter := append(toolSeriesFilter(id, series), bson.E{Key: "seq", Value: seqRange(seq, through)})
	events, err := s.feedFind(ctx, b, filter, nil, 1, feedToolIndex, bson.D{{Key: "seq", Value: 1}})
	return len(events) > 0, err
}
