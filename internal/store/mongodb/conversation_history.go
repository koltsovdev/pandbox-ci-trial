package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Older records can seal an admission key before a conversation exists.
func unadmittedHistoryReceipt() bson.M {
	return bson.M{"status": conversation.StatusFailed, "event_seq": 0, "launch_session": bson.M{"$exists": false}}
}

func (s *Store) HistorySession(ctx context.Context, ownerID, id string) (string, error) {
	var record struct {
		SessionID string `bson:"session_id"`
	}
	filter := bson.M{"_id": id, "owner_id": ownerID, "$nor": bson.A{unadmittedHistoryReceipt()}}
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, filter,
		options.FindOne().SetProjection(bson.M{"_id": 0, "session_id": 1})).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return record.SessionID, err
}

func (s *Store) ConversationsOn(ctx context.Context, ownerID, sessionID string) ([]conversation.HistoryConversation, error) {
	filter := bson.M{"owner_id": ownerID, "session_id": sessionID, "$nor": bson.A{unadmittedHistoryReceipt()}}
	fields := bson.M{
		"_id": 1, "status": 1, "created_at": 1,
		"canonical": bson.M{"$eq": bson.A{"$launch_session", sessionID}},
	}
	cursor, err := s.database.Collection(ConversationsCollection).Find(ctx, filter,
		options.Find().SetProjection(fields).SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	items := []conversation.HistoryConversation{}
	err = cursor.All(ctx, &items)
	return items, err
}

func (s *Store) ConversationHistoryWindow(ctx context.Context, id string, query conversation.HistoryQuery) (conversation.HistoryWindow, error) {
	// Freeze the published tail before scanning. A later insert is read by
	// the next forward request, even if the saved state already names it.
	tail, err := s.lastStoredEvent(ctx, id)
	if err != nil {
		return conversation.HistoryWindow{}, err
	}
	floor, err := s.storedEventFloor(ctx, id)
	if err != nil {
		return conversation.HistoryWindow{}, err
	}
	lower, upper, order := floor, tail, -1
	if query.After != nil {
		lower, order = max(lower, *query.After), 1
	}
	if query.Before != nil {
		upper = min(upper, *query.Before-1)
	}
	var events, preceding []conversation.Event
	if lower < upper {
		events, err = s.readEventPage(ctx, id, bson.M{"$gt": int64(lower), "$lte": int64(upper)}, order, query.Limit)
		if err != nil {
			return conversation.HistoryWindow{}, err
		}
		if query.ContextLimit > 0 && len(events) > 0 {
			first := events[0].Seq
			if order < 0 {
				first = events[len(events)-1].Seq
			}
			if first > floor+1 {
				preceding, err = s.readEventPage(ctx, id, bson.M{"$gt": int64(floor), "$lt": int64(first)}, -1, query.ContextLimit)
				if err != nil {
					return conversation.HistoryWindow{}, err
				}
			}
		}
		// Retention durably writes the floor before deletion. Read it from
		// Mongo again so a concurrent deletion (even from another Manager)
		// cannot advance the client across a prefix without declaring it.
		floor, err = s.storedEventFloor(ctx, id)
		if err != nil {
			return conversation.HistoryWindow{}, err
		}
	}
	return conversation.HistoryWindow{Events: events, Context: preceding, Floor: floor, PublishedThrough: max(floor, tail)}, nil
}
