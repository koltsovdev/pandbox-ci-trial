package mongodb

import (
	"context"
	"errors"
	"log/slog"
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

// applyUnread adds the unread count of each sandbox's current conversation.
// The list does not wait for it to work: a failure marks the counts unknown
// and is logged once until a count works again.
func (s *Store) applyUnread(ctx context.Context, ownerID string, ids []string, result map[string]workspace.SessionConversation) {
	from := s.unreadFrom.Load()
	if from == nil || !s.unreadReady.Load() {
		return
	}
	counts, err := s.unreadOf(ctx, ownerID, ids, *from)
	if err == nil {
		s.unreadFailed.Store(false)
	} else if !errors.Is(err, context.Canceled) && !s.unreadFailed.Swap(true) {
		slog.Warn("Unread counts not read; the session list keeps the previous ones", "event", "unread_count_failed", "error", err)
	}
	for _, id := range ids {
		if metadata, ok := result[id]; ok {
			metadata.Unread, metadata.UnreadUnknown = counts[id], err != nil
			result[id] = metadata
		}
	}
}

// unreadOf counts the unread messages of the sandboxes' current
// conversations: the ones their chats open.
func (s *Store) unreadOf(ctx context.Context, ownerID string, ids []string, from time.Time) (map[string]int, error) {
	current, err := s.currentConversations(ctx, ownerID, ids)
	if err != nil || len(current) == 0 {
		return nil, err
	}
	conversations := make([]string, 0, len(current))
	for id := range current {
		conversations = append(conversations, id)
	}
	cursor, err := s.database.Collection(ConversationsCollection).Aggregate(ctx, unreadPipeline(conversations, from))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID     string `bson:"_id"`
		Unread int    `bson:"unread"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		counts[current[row.ID]] = row.Unread
	}
	return counts, nil
}

// currentConversations maps the current conversation of each sandbox that
// has one to the sandbox.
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
			current[items[index].ID] = sessionID
		}
	}
	return current, nil
}

// unreadPipeline counts, for each conversation, the events
// conversation.Event.CountsAsUnread counts above the read place and the
// removed history, not older than from. The limit follows the filter, so
// other events between the messages do not use it up.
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
				{{Key: "$limit", Value: conversation.UnreadLimit}},
				{{Key: "$count", Value: "count"}},
			},
		}}},
		{{Key: "$project", Value: bson.M{"unread": first("$unread.count")}}},
	}
}
