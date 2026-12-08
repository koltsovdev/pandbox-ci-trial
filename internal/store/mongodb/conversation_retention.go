package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ConversationRetentionCollection holds the small records conversations
// keep beside their history: subagent links (kind "link") and event floors
// (kind "floor"). The history limit never removes them.
const ConversationRetentionCollection = "conversation_retention"

// InsertSubagentLink stores link unless a link with its ID is stored and
// returns the stored one. The insert is idempotent by key: a repeat, also
// after a lost acknowledgement, returns the first link unchanged.
func (s *Store) InsertSubagentLink(ctx context.Context, link conversation.SubagentLink) (conversation.SubagentLink, error) {
	if err := s.checkMutation(); err != nil {
		return conversation.SubagentLink{}, err
	}
	collection := s.database.Collection(ConversationRetentionCollection)
	var stored conversation.SubagentLink
	err := collection.FindOneAndUpdate(ctx, bson.M{"_id": link.ID}, bson.M{"$setOnInsert": link},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&stored)
	if mongo.IsDuplicateKeyError(err) {
		// A concurrent upsert of the same key inserted it first.
		err = collection.FindOne(ctx, bson.M{"_id": link.ID}).Decode(&stored)
	}
	if err != nil {
		return conversation.SubagentLink{}, err
	}
	return stored, nil
}

// SubagentLinkByID reads one link by its key.
func (s *Store) SubagentLinkByID(ctx context.Context, id string) (conversation.SubagentLink, bool, error) {
	var link conversation.SubagentLink
	err := s.database.Collection(ConversationRetentionCollection).FindOne(ctx, bson.M{"_id": id, "kind": retentionLinkKind}).Decode(&link)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return conversation.SubagentLink{}, false, nil
	}
	if err != nil {
		return conversation.SubagentLink{}, false, err
	}
	return link, true, nil
}

// Kinds of conversation_retention records.
const (
	retentionLinkKind  = "link"
	retentionFloorKind = "floor"
)

// conversationRetentionValidator: a link names its conversation, its
// participant and its child; a floor its conversation and the sequence
// through which its events are removed.
func conversationRetentionValidator() bson.M {
	schema := jsonSchema([]string{"kind", "conversation_id"}, bson.M{
		"kind":            bson.M{"enum": bson.A{retentionLinkKind, retentionFloorKind}},
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1},
	})
	schema["$jsonSchema"].(bson.M)["anyOf"] = bson.A{
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{retentionLinkKind}}, "role": bson.M{"bsonType": "string", "minLength": 1},
			"provider": bson.M{"bsonType": "string", "minLength": 1}, "child_id": bson.M{"bsonType": "string", "minLength": 1}},
			"required": bson.A{"role", "provider", "child_id"}},
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{retentionFloorKind}},
			"events_through": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "events_deleted_through": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}},
			"required": bson.A{"events_through"}},
	}
	return schema
}
