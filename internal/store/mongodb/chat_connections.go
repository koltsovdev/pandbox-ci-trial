package mongodb

import (
	"context"
	"errors"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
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
