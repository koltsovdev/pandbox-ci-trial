package mongodb

import (
	"context"
	"errors"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var _ chatintegrations.RoomConnectionStore = (*Store)(nil)

func classifyChatInsert(err error) error {
	if err != nil && (errors.Is(err, context.Canceled) || mongo.IsTimeout(err) || mongo.IsNetworkError(err)) {
		return errors.Join(chatintegrations.ErrConnectUnconfirmed, err)
	}
	return err
}

// Read both physical link stores, even when a bot is disabled or its bound
// user has changed. A dormant link still occupies the conversation.
func (s *Store) ChatLinksForConversations(ctx context.Context, ids []string) ([]chatintegrations.ChatLink, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	filter := bson.M{"conversation_id": bson.M{"$in": ids}}
	projection := options.Find().SetProjection(bson.M{
		"conversation_id": 1, "instance": 1, "channel_id": 1, "bot_id": 1, "chat_id": 1,
	})
	var links []chatintegrations.ChatLink
	for _, collection := range []string{MattermostLinksCollection, TelegramLinksCollection} {
		cursor, err := s.database.Collection(collection).Find(ctx, filter, projection)
		if err != nil {
			return nil, err
		}
		var rows []struct {
			ID             bson.ObjectID `bson:"_id"`
			ConversationID string        `bson:"conversation_id"`
			Instance       string        `bson:"instance"`
			ChannelID      string        `bson:"channel_id"`
			BotID          int64         `bson:"bot_id"`
			ChatID         int64         `bson:"chat_id"`
		}
		if err := cursor.All(ctx, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			link := chatintegrations.ChatLink{ConversationID: row.ConversationID, Generation: row.ID.Hex()}
			if collection == MattermostLinksCollection {
				link.Provider, link.Instance, link.ChatID = chatintegrations.IntegrationMattermost, row.Instance, row.ChannelID
			} else {
				link.Provider = chatintegrations.IntegrationTelegram
				link.Instance, link.ChatID = strconv.FormatInt(row.BotID, 10), strconv.FormatInt(row.ChatID, 10)
			}
			links = append(links, link)
		}
	}
	return links, nil
}

// OpenChatConversations mirrors OpenConversationIDOn, including the order
// for older rooms without an open_session claim. The first ID wins before
// callers filter stopping and service-controlled rooms.
func (s *Store) OpenChatConversations(ctx context.Context, owner string, sessions []string) ([]conversation.Conversation, error) {
	filter := openConversationFilter(owner, "")
	filter["session_id"] = bson.M{"$in": sessions}
	projection := bson.M{
		"owner_id": 1, "session_id": 1, "status": 1, "stop_status": 1, "service_controlled": 1,
		"agents.role": 1, "agents.spec": 1, "agents.context": 1,
		// Keep the evidence for Participant.runningSelectionView.
		"agents.generation": 1, "agents.execution_id": 1, "agents.state": 1, "agents.wait": 1,
		"agents.process_ended": 1, "agents.confirmed": 1, "agents.ending": 1,
	}
	cursor, err := s.database.Collection(ConversationsCollection).Find(ctx, filter, options.Find().SetProjection(projection).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var rooms []conversation.Conversation
	if err := cursor.All(ctx, &rooms); err != nil {
		return nil, err
	}
	return rooms, nil
}

// ChatProfileNames needs neither build readiness nor service start marks.
func (s *Store) ChatProfileNames(ctx context.Context, owner string, ids []string) (map[string]string, error) {
	filter := bson.M{"active": true, "_id": bson.M{"$in": ids}, "$or": bson.A{
		bson.M{"owner_id": owner, "_id": bson.M{"$ne": environment.DefaultProfileID}},
		bson.M{"owner_id": defaultProfileOwner, "_id": environment.DefaultProfileID},
	}}
	cursor, err := s.profileCollection().Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1, "name": 1}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var profiles []environment.Profile
	if err := cursor.All(ctx, &profiles); err != nil {
		return nil, err
	}
	names := make(map[string]string, len(profiles))
	for _, profile := range profiles {
		names[profile.ID] = profile.Name
	}
	return names, nil
}
