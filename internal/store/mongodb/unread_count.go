package mongodb

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// visibleText matches a text strings.TrimSpace leaves something of: its
// class is unicode.IsSpace.
const visibleText = `[^\s\x{0085}\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}]`

// unreadMessages are how many messages of a conversation are unread, up to
// conversation.UnreadLimit, and the sequence of the first one. Both come from
// one read and are zero together.
type unreadMessages struct {
	Count int
	First uint64
}

// applyUnread adds the unread count of each sandbox's current conversation.
// The list does not wait for it to work: a failure marks the counts unknown
// and is logged once until a count works again.
func (s *Store) applyUnread(ctx context.Context, ownerID string, ids []string, result map[string]workspace.SessionConversation) {
	from := s.unreadFrom.Load()
	if from == nil || !s.unreadReady.Load() {
		return
	}
	current, err := s.currentConversations(ctx, ownerID, ids)
	var counts map[string]unreadMessages
	if err == nil && len(current) > 0 {
		counts, err = s.unreadOf(ctx, slices.Collect(maps.Values(current)), *from)
	}
	if err == nil {
		s.unreadFailed.Store(false)
	} else if !errors.Is(err, context.Canceled) && !s.unreadFailed.Swap(true) {
		slog.Warn("Unread counts not read", "event", "unread_count_failed", "error", err)
	}
	for _, id := range ids {
		if metadata, ok := result[id]; ok {
			conversationID, found := current[id]
			metadata.UnreadConversationID = conversationID
			count := counts[conversationID]
			metadata.Unread, metadata.FirstUnreadSeq = count.Count, count.First
			// A successful lookup with no current conversation means zero,
			// even if counting other conversations failed.
			metadata.UnreadUnknown = err != nil && (current == nil || found)
			result[id] = metadata
		}
	}
}

// unreadOf counts unread messages by conversation ID.
func (s *Store) unreadOf(ctx context.Context, conversations []string, from time.Time) (map[string]unreadMessages, error) {
	cursor, err := s.database.Collection(ConversationsCollection).Aggregate(ctx, unreadPipeline(conversations, from))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID     string `bson:"_id"`
		Unread int    `bson:"unread"`
		First  uint64 `bson:"first"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	counts := make(map[string]unreadMessages, len(rows))
	for _, row := range rows {
		counts[row.ID] = unreadMessages{Count: row.Unread, First: row.First}
	}
	return counts, nil
}

// currentConversations maps each sandbox with a current conversation to its ID.
// Only a failed lookup returns a nil map.
func (s *Store) currentConversations(ctx context.Context, ownerID string, ids []string) (map[string]string, error) {
	fields := bson.M{"_id": 1, "status": 1, "session_id": 1, "canonical": bson.M{"$eq": bson.A{"$launch_session", "$session_id"}}}
	cursor, err := s.database.Collection(ConversationsCollection).Find(ctx,
		bson.M{"owner_id": ownerID, "session_id": bson.M{"$in": ids}, "$nor": bson.A{unadmittedHistoryReceipt()}}, options.Find().SetProjection(fields))
	if err != nil {
		return nil, err
	}
	var rows []linkedSessionConversation
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	saved := make(map[string][]conversation.HistoryConversation, len(ids))
	for _, row := range rows {
		saved[row.SessionID] = append(saved[row.SessionID], row.HistoryConversation)
	}
	current := make(map[string]string, len(saved))
	for sessionID, items := range saved {
		if index := conversation.CurrentConversation(items); index >= 0 {
			current[sessionID] = items[index].ID
		}
	}
	return current, nil
}

// unreadPipeline counts, for each conversation, the events
// conversation.Event.CountsAsUnread counts above the read place and the
// removed history, not older than from, and finds the first of them. The limit
// follows the filter, so other events between the messages do not use it up.
// The sort makes the counted ones the earliest; the count's index gives this
// order, so nothing is read for it.
func unreadPipeline(conversations []string, from time.Time) mongo.Pipeline {
	first := func(field string) bson.M { return bson.M{"$ifNull": bson.A{bson.M{"$first": field}, 0}} }
	return mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"_id": bson.M{"$in": conversations}}}},
		{{Key: "$project", Value: bson.M{"floor": bson.M{"$concat": bson.A{floorID(""), "$_id"}}}}},
		{{Key: "$lookup", Value: bson.M{"from": ConversationReadsCollection, "localField": "_id", "foreignField": "_id", "as": "read"}}},
		{{Key: "$lookup", Value: bson.M{"from": ConversationRetentionCollection, "localField": "floor", "foreignField": "_id", "as": "removed"}}},
		{{Key: "$lookup", Value: bson.M{
			"from": ConversationEventsCollection, "localField": "_id", "foreignField": "conversation_id", "as": "unread",
			"let": bson.M{"after": bson.M{"$max": bson.A{first("$read.through"), first("$removed.events_through")}}},
			"pipeline": mongo.Pipeline{
				{{Key: "$match", Value: bson.M{
					"role": conversation.Primary, "type": bson.M{"$in": unreadEventTypes}, "at": bson.M{"$gte": from},
					"$or":   bson.A{bson.M{"type": conversation.EventAgentFileExport}, bson.M{"data.text": bson.Regex{Pattern: visibleText}}},
					"$expr": bson.M{"$gt": bson.A{"$seq", "$$after"}},
				}}},
				{{Key: "$sort", Value: bson.D{{Key: "seq", Value: 1}}}},
				{{Key: "$limit", Value: conversation.UnreadLimit}},
				{{Key: "$group", Value: bson.M{"_id": nil, "count": bson.M{"$sum": 1}, "first": bson.M{"$min": "$seq"}}}},
			},
		}}},
		{{Key: "$project", Value: bson.M{"unread": first("$unread.count"), "first": first("$unread.first")}}},
	}
}
