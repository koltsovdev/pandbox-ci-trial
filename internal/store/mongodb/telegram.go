package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const TelegramLinksCollection = "telegram_room_links"

var _ telegram.Links = (*Store)(nil)

func telegramLinksValidator() bson.M {
	return jsonSchema([]string{"owner_id", "bot_id", "chat_id", "conversation_id"}, bson.M{
		"owner_id":              bson.M{"bsonType": "string", "minLength": 1},
		"bot_id":                bson.M{"bsonType": "long", "minimum": 1},
		"chat_id":               bson.M{"bsonType": "long"},
		"conversation_id":       bson.M{"bsonType": "string", "minLength": 1},
		"delivered_seq":         bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		"status_message_id":     bson.M{"bsonType": "long", "minimum": 1},
		"migrated_from_chat_id": bson.M{"bsonType": "long", "maximum": -1},
	})
}

func telegramLinkIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{{
		Keys:    bson.D{{Key: "owner_id", Value: 1}, {Key: "bot_id", Value: 1}, {Key: "chat_id", Value: 1}},
		Options: options.Index().SetName("owner_bot_chat").SetUnique(true),
	}}
}

type telegramDeliveryRecord struct {
	telegram.Link   `bson:",inline"`
	ID              bson.ObjectID `bson:"_id,omitempty"`
	DeliveredSeq    *uint64       `bson:"delivered_seq,omitempty"`
	StatusMessageID int64         `bson:"status_message_id,omitempty"`
	MigratedFrom    int64         `bson:"migrated_from_chat_id,omitempty"`
}

func (s *Store) TelegramLinks(ctx context.Context, owner string, botID int64) ([]telegram.Link, error) {
	cursor, err := s.database.Collection(TelegramLinksCollection).Find(ctx, bson.M{"owner_id": owner, "bot_id": botID})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var links []telegram.Link
	err = cursor.All(ctx, &links)
	return links, err
}

func (s *Store) TelegramLink(ctx context.Context, owner string, botID, chatID int64) (telegram.Link, error) {
	var link telegram.Link
	err := s.database.Collection(TelegramLinksCollection).FindOne(ctx, bson.M{"owner_id": owner, "bot_id": botID, "chat_id": chatID}).Decode(&link)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = telegram.ErrNoLink
	}
	return link, err
}

func (s *Store) InsertTelegramConnectedLink(ctx context.Context, link telegram.Link, seq uint64) (string, error) {
	if err := s.checkMutation(); err != nil {
		return "", err
	}
	id := bson.NewObjectID()
	_, err := s.database.Collection(TelegramLinksCollection).InsertOne(ctx, telegramDeliveryRecord{ID: id, Link: link, DeliveredSeq: &seq})
	return id.Hex(), classifyChatInsert(err)
}

func telegramLinkFilter(link telegram.Link) bson.M {
	return bson.M{"owner_id": link.OwnerID, "bot_id": link.BotID, "chat_id": link.ChatID, "conversation_id": link.ConversationID}
}

func (s *Store) MoveTelegramLink(ctx context.Context, link telegram.Link, generation string, chatID int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if link.ChatID >= 0 || chatID >= 0 || link.ChatID == chatID {
		return errors.New("invalid Telegram group migration")
	}
	filter, err := telegramGenerationFilter(link, generation)
	if err != nil {
		return err
	}
	filter["migrated_from_chat_id"] = bson.M{"$exists": false}
	// Keep the record's generation and cursor. The unique owner/bot/chat
	// index rejects a collision without replacing either conversation.
	result, err := s.database.Collection(TelegramLinksCollection).UpdateOne(ctx, filter, bson.M{
		"$set":   bson.M{"chat_id": chatID, "migrated_from_chat_id": link.ChatID},
		"$unset": bson.M{"status_message_id": ""},
	})
	if err == nil && result.MatchedCount != 1 {
		return delivery.ErrLinkChanged
	}
	return err
}

func (s *Store) TelegramMigrationSource(ctx context.Context, link telegram.Link, generation string) (int64, error) {
	filter, err := telegramGenerationFilter(link, generation)
	if err != nil {
		return 0, err
	}
	var record telegramDeliveryRecord
	err = s.database.Collection(TelegramLinksCollection).FindOne(ctx, filter).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, delivery.ErrLinkChanged
	}
	return record.MigratedFrom, err
}

func (s *Store) TelegramCheckpoint(ctx context.Context, link telegram.Link) (delivery.Checkpoint, error) {
	var record telegramDeliveryRecord
	if err := s.database.Collection(TelegramLinksCollection).FindOne(ctx, telegramLinkFilter(link)).Decode(&record); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return delivery.Checkpoint{}, delivery.ErrLinkChanged
		}
		return delivery.Checkpoint{}, err
	}
	checkpoint := delivery.Checkpoint{Generation: record.ID.Hex(), LinkedAt: record.ID.Timestamp()}
	if record.DeliveredSeq != nil {
		checkpoint.Seq, checkpoint.Seeded = *record.DeliveredSeq, true
	}
	return checkpoint, nil
}

func (s *Store) AdvanceTelegramCheckpoint(ctx context.Context, link telegram.Link, previous delivery.Checkpoint, seq uint64) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter, err := checkpointAdvanceFilter(telegramLinkFilter(link), previous, seq)
	if err != nil || filter == nil {
		return false, err
	}
	result, err := s.database.Collection(TelegramLinksCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"delivered_seq": seq}})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) TelegramStatusMessage(ctx context.Context, link telegram.Link, generation string) (int64, error) {
	filter, err := telegramGenerationFilter(link, generation)
	if err != nil {
		return 0, err
	}
	var record telegramDeliveryRecord
	err = s.database.Collection(TelegramLinksCollection).FindOne(ctx, filter).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = delivery.ErrLinkChanged
	}
	return record.StatusMessageID, err
}

func (s *Store) SaveTelegramStatusMessage(ctx context.Context, link telegram.Link, generation string, messageID int64) error {
	return s.updateTelegramStatusMessage(ctx, link, generation, messageID, bson.M{"$set": bson.M{"status_message_id": messageID}})
}

func (s *Store) ClearTelegramStatusMessage(ctx context.Context, link telegram.Link, generation string, messageID int64) error {
	return s.updateTelegramStatusMessage(ctx, link, generation, messageID, bson.M{"$unset": bson.M{"status_message_id": ""}})
}

// A missing ID makes both writes retryable after a lost acknowledgement.
// Clearing an old ID must never remove a replacement.
func (s *Store) updateTelegramStatusMessage(ctx context.Context, link telegram.Link, generation string, messageID int64, update bson.M) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if messageID <= 0 {
		return errors.New("invalid Telegram status message ID")
	}
	filter, err := telegramGenerationFilter(link, generation)
	if err != nil {
		return err
	}
	filter["$or"] = bson.A{
		bson.M{"status_message_id": bson.M{"$exists": false}},
		bson.M{"status_message_id": messageID},
	}
	result, err := s.database.Collection(TelegramLinksCollection).UpdateOne(ctx, filter, update)
	if err == nil && result.MatchedCount != 1 {
		return delivery.ErrLinkChanged
	}
	return err
}

func (s *Store) DeleteTelegramLink(ctx context.Context, link telegram.Link, generation string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter, err := telegramGenerationFilter(link, generation)
	if err != nil {
		return err
	}
	result, err := s.database.Collection(TelegramLinksCollection).DeleteOne(ctx, filter)
	if err == nil && result.DeletedCount != 1 {
		return delivery.ErrLinkChanged
	}
	return err
}

func telegramGenerationFilter(link telegram.Link, generation string) (bson.M, error) {
	id, err := bson.ObjectIDFromHex(generation)
	if err != nil || id.IsZero() {
		return nil, delivery.ErrLinkChanged
	}
	filter := telegramLinkFilter(link)
	filter["_id"] = id
	return filter, nil
}
