package mongodb

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ConversationReadsCollection holds one small record per conversation the
// owner has read: how far. It is kept as long as the conversation, and the
// history limit never removes it.
const ConversationReadsCollection = "conversation_reads"

func conversationReadValidator() bson.M {
	return jsonSchema([]string{"owner_id", "through"}, bson.M{
		"owner_id": bson.M{"bsonType": "string", "minLength": 1},
		"through":  bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
	})
}

// ReadThrough is the last sequence the owner has read, 0 when nothing was.
func (s *Store) ReadThrough(ctx context.Context, conversationID string) (uint64, error) {
	var read struct {
		Through int64 `bson:"through"`
	}
	err := s.database.Collection(ConversationReadsCollection).FindOne(ctx, bson.M{"_id": conversationID}).Decode(&read)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	return uint64(read.Through), err
}

// AdvanceRead moves the read place forward and reports whether it moved. Two
// devices may write at once: the later place wins whatever their order.
func (s *Store) AdvanceRead(ctx context.Context, ownerID, conversationID string, through uint64) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	advance := func() (*mongo.UpdateResult, error) {
		return s.database.Collection(ConversationReadsCollection).UpdateOne(ctx, bson.M{"_id": conversationID, "owner_id": ownerID},
			bson.M{"$max": bson.M{"through": int64(through)}}, options.UpdateOne().SetUpsert(true))
	}
	result, err := advance()
	if mongo.IsDuplicateKeyError(err) {
		// A concurrent first write inserted the record.
		result, err = advance()
	}
	if err != nil {
		return false, err
	}
	return result.ModifiedCount > 0 || result.UpsertedCount > 0, nil
}
