package mongodb

import (
	"context"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const sessionConversationBatchSize = 128

// SessionConversations projects sidebar metadata for each requested sandbox
// with visible history. Both sides of the lookup are scoped to the owner.
// The existing session_conversation_history index supports the lookup order.
func (s *Store) SessionConversations(ctx context.Context, ownerID string, ids []string, links chatintegrations.ConversationLinks) (map[string]workspace.SessionConversation, error) {
	result := make(map[string]workspace.SessionConversation, len(ids))
	open := openConversationFilter(ownerID, "")
	delete(open, "session_id") // supplied by the lookup's session join
	for batch := range slices.Chunk(ids, sessionConversationBatchSize) {
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"_id": bson.M{"$in": batch}, "owner_id": ownerID}}},
			{{Key: "$lookup", Value: bson.M{
				"from": ConversationsCollection, "localField": "_id", "foreignField": "session_id", "as": "conversation",
				"pipeline": mongo.Pipeline{
					{{Key: "$match", Value: bson.M{"owner_id": ownerID, "$nor": bson.A{unadmittedHistoryReceipt()}}}},
					{{Key: "$sort", Value: bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}}},
					{{Key: "$limit", Value: 1}},
					{{Key: "$project", Value: bson.M{
						"_id": 0, "activity_at": 1, "service_controlled": 1,
						"participants": bson.M{"$size": "$agents"}, "asks_questions": "$configuration.ask_questions",
					}}},
				},
			}}},
			{{Key: "$unwind", Value: "$conversation"}},
			{{Key: "$lookup", Value: bson.M{
				"from": ConversationsCollection, "localField": "_id", "foreignField": "session_id", "as": "open",
				"pipeline": mongo.Pipeline{
					{{Key: "$match", Value: open}},
					{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
					{{Key: "$limit", Value: 1}},
					{{Key: "$project", Value: bson.M{"_id": 0, "agents.role": 1, "agents.state": 1, "agents.background": 1,
						"agents.background_overflow": 1, "agents.spec.kind": 1, "agents.gapped": 1, "agents.execution_id": 1, "agents.process_ended": 1,
						"agents.turn_id": 1, "agents.active_tools.name": 1,
						"questions.number": 1, "questions.state": 1, "questions.action.state": 1, "merge_requests.number": 1, "merge_requests.stage": 1, "merge_requests.action.state": 1}}},
				},
			}}},
			{{Key: "$project", Value: bson.M{"_id": 1, "conversation": 1, "open": 1}}},
		}
		cursor, err := s.database.Collection(SessionsCollection).Aggregate(ctx, pipeline)
		if err != nil {
			return nil, err
		}
		var rows []struct {
			ID           string `bson:"_id"`
			Conversation struct {
				ActivityAt        time.Time `bson:"activity_at"`
				Participants      int       `bson:"participants"`
				AsksQuestions     bool      `bson:"asks_questions"`
				ServiceControlled bool      `bson:"service_controlled"`
			} `bson:"conversation"`
			Open []conversation.Conversation `bson:"open"`
		}
		if err := cursor.All(ctx, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			metadata := workspace.SessionConversation{ActivityAt: row.Conversation.ActivityAt, Integration: links.Integration(""),
				AsksQuestions: row.Conversation.AsksQuestions, ServiceControlled: row.Conversation.ServiceControlled}
			if len(row.Open) != 0 {
				work := row.Open[0].WorkSummary()
				metadata.Work, metadata.OpenQuestions = &work, row.Open[0].OpenQuestions()
			}
			switch row.Conversation.Participants {
			case 1:
				metadata.Mode = workspace.SessionModeSolo
			case 2:
				metadata.Mode = workspace.SessionModePair
			}
			result[row.ID] = metadata
		}
	}
	if len(result) > 0 {
		if err := s.applySessionIntegrations(ctx, ownerID, links, result); err != nil {
			return nil, err
		}
	}
	for batch := range slices.Chunk(ids, sessionConversationBatchSize) {
		s.applyUnread(ctx, ownerID, batch, result)
	}
	return result, nil
}

type linkedSessionConversation struct {
	conversation.HistoryConversation `bson:",inline"`
	SessionID                        string `bson:"session_id"`
}

func (c linkedSessionConversation) before(other linkedSessionConversation) bool {
	if c.Status.Terminal() != other.Status.Terminal() {
		return !c.Status.Terminal()
	}
	if !c.CreatedAt.Equal(other.CreatedAt) {
		return c.CreatedAt.After(other.CreatedAt)
	}
	return c.ID > other.ID
}

// Resolve only the IDs verified by the integration services. An older linked
// conversation can still identify a sandbox whose latest conversation uses API.
func (s *Store) applySessionIntegrations(ctx context.Context, ownerID string, links chatintegrations.ConversationLinks, result map[string]workspace.SessionConversation) error {
	ids := make([]string, 0, len(links.Mattermost)+len(links.Telegram))
	for id, linked := range links.Mattermost {
		if linked {
			ids = append(ids, id)
		}
	}
	for id, linked := range links.Telegram {
		if linked && !links.Mattermost[id] {
			ids = append(ids, id)
		}
	}
	best := make(map[string]linkedSessionConversation)
	fields := bson.M{"_id": 1, "session_id": 1, "status": 1, "created_at": 1}
	for batch := range slices.Chunk(ids, sessionConversationBatchSize) {
		filter := bson.M{"owner_id": ownerID, "_id": bson.M{"$in": batch}, "$nor": bson.A{unadmittedHistoryReceipt()}}
		cursor, err := s.database.Collection(ConversationsCollection).Find(ctx, filter, options.Find().SetProjection(fields))
		if err != nil {
			return err
		}
		var rows []linkedSessionConversation
		if err := cursor.All(ctx, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			metadata, wanted := result[row.SessionID]
			if !wanted {
				continue
			}
			integration := links.Integration(row.ID)
			previous, confirmed := best[row.SessionID]
			if integration == chatintegrations.IntegrationUnknown {
				if confirmed {
					continue
				}
			} else {
				if confirmed && !row.before(previous) {
					continue
				}
				best[row.SessionID] = row
			}
			metadata.Integration = integration
			result[row.SessionID] = metadata
		}
	}
	return nil
}
