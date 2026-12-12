package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const MattermostLinksCollection = "mattermost_room_links"

var (
	_ mattermost.Links          = (*Store)(nil)
	_ mattermost.InputPositions = (*Store)(nil)
	_ mattermost.CreatedRooms   = (*Store)(nil)
)

func mattermostLinksValidator() bson.M {
	return jsonSchema([]string{"instance", "channel_id", "conversation_id"}, bson.M{
		"instance":        bson.M{"bsonType": "string", "minLength": 1},
		"channel_id":      bson.M{"bsonType": "string", "minLength": 1},
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1},
		"delivered_seq":   bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		"read_position":   mattermostInputPositionSchema(),
		"output_threads":  mattermostOutputThreadsSchema(),
	})
}

func mattermostInputPositionSchema() bson.M {
	return bson.M{"bsonType": "object", "required": bson.A{"create_at", "post_id", "after"}, "properties": bson.M{
		"create_at": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
		"post_id":   bson.M{"bsonType": "string", "minLength": 1},
		"after":     bson.M{"bsonType": "string"},
	}}
}

func mattermostOriginSchema() bson.M {
	identity := bson.M{"bsonType": "string", "minLength": 1}
	return bson.M{"bsonType": "object", "required": bson.A{"instance", "binding_id", "user_id", "channel_id", "delivered_seq", "read_position"},
		"properties": bson.M{
			"instance": identity, "binding_id": identity, "user_id": identity, "channel_id": identity,
			"delivered_seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"read_position": mattermostInputPositionSchema(),
		}}
}

func mattermostLinkIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{{
		Keys:    bson.D{{Key: "instance", Value: 1}, {Key: "channel_id", Value: 1}},
		Options: options.Index().SetName("instance_channel").SetUnique(true),
	}}
}

func (s *Store) MattermostLinks(ctx context.Context, instance string) ([]mattermost.Link, error) {
	cursor, err := s.database.Collection(MattermostLinksCollection).Find(ctx, bson.M{"instance": instance})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var links []mattermost.Link
	err = cursor.All(ctx, &links)
	return links, err
}

// MattermostConversationLinks returns at most two candidates. Two suffice
// to refuse export when the conversation has multiple possible destinations.
func (s *Store) MattermostConversationLinks(ctx context.Context, instance, conversationID string) ([]mattermost.Link, error) {
	cursor, err := s.database.Collection(MattermostLinksCollection).Find(ctx,
		bson.M{"instance": instance, "conversation_id": conversationID}, options.Find().SetLimit(2))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var links []mattermost.Link
	err = cursor.All(ctx, &links)
	return links, err
}

func (s *Store) MattermostLink(ctx context.Context, instance, channelID string) (mattermost.Link, error) {
	var link mattermost.Link
	err := s.database.Collection(MattermostLinksCollection).FindOne(ctx, bson.M{"instance": instance, "channel_id": channelID}).Decode(&link)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = mattermost.ErrNoLink
	}
	return link, err
}

type mattermostDeliveryRecord struct {
	mattermost.Link `bson:",inline"`
	ID              bson.ObjectID             `bson:"_id,omitempty"`
	DeliveredSeq    *uint64                   `bson:"delivered_seq,omitempty"`
	ReadPosition    *mattermost.InputPosition `bson:"read_position,omitempty"`
	OutputThreads   *mattermostOutputThreads  `bson:"output_threads,omitempty"`
}

func (s *Store) InsertMattermostLink(ctx context.Context, link mattermost.Link) error {
	return s.insertMattermostLink(ctx, mattermostDeliveryRecord{Link: link})
}

// InsertMattermostLinkAt saves a new link and its seed in the same write.
func (s *Store) InsertMattermostLinkAt(ctx context.Context, link mattermost.Link, seq uint64) error {
	return s.insertMattermostLink(ctx, mattermostDeliveryRecord{Link: link, DeliveredSeq: &seq})
}

func (s *Store) insertMattermostLink(ctx context.Context, record mattermostDeliveryRecord) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(MattermostLinksCollection).InsertOne(ctx, record)
	return err
}

func (s *Store) DeleteMattermostLink(ctx context.Context, link mattermost.Link, generation string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter, err := mattermostGenerationFilter(link, generation)
	if err != nil {
		return err
	}
	result, err := s.database.Collection(MattermostLinksCollection).DeleteOne(ctx, filter)
	if err != nil {
		return err
	}
	if result.DeletedCount != 1 {
		return delivery.ErrLinkChanged
	}
	return nil
}

// MattermostLinkGeneration verifies the exact link independently of its delivery cursor.
func (s *Store) MattermostLinkGeneration(ctx context.Context, link mattermost.Link) (string, error) {
	var record struct {
		ID bson.ObjectID `bson:"_id"`
	}
	err := s.database.Collection(MattermostLinksCollection).FindOne(ctx, mattermostLinkFilter(link),
		options.FindOne().SetProjection(bson.M{"_id": 1})).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = delivery.ErrLinkChanged
	}
	if err != nil {
		return "", err
	}
	return record.ID.Hex(), nil
}

func (s *Store) MattermostCheckpoint(ctx context.Context, link mattermost.Link) (mattermost.OutputCheckpoint, error) {
	var record mattermostDeliveryRecord
	err := s.database.Collection(MattermostLinksCollection).FindOne(ctx, mattermostLinkFilter(link)).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return mattermost.OutputCheckpoint{}, delivery.ErrLinkChanged
	}
	if err != nil {
		return mattermost.OutputCheckpoint{}, err
	}
	checkpoint := mattermost.OutputCheckpoint{Checkpoint: delivery.Checkpoint{Generation: record.ID.Hex()}}
	if record.DeliveredSeq != nil {
		checkpoint.Seq, checkpoint.Seeded = *record.DeliveredSeq, true
		if record.OutputThreads != nil && record.OutputThreads.Seq == checkpoint.Seq {
			checkpoint.Threads = record.OutputThreads.Threads
		}
	}
	return checkpoint, nil
}

func (s *Store) AdvanceMattermostCheckpoint(ctx context.Context, link mattermost.Link, previous delivery.Checkpoint, seq uint64,
	threads *mattermost.OutputThreads) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter, err := checkpointAdvanceFilter(mattermostLinkFilter(link), previous, seq)
	if err != nil || filter == nil {
		return false, err
	}
	set := bson.M{"delivered_seq": seq}
	if threads != nil {
		set["output_threads"] = mattermostOutputThreads{Seq: seq, Threads: *threads}
	}
	result, err := s.database.Collection(MattermostLinksCollection).UpdateOne(ctx, filter, bson.M{"$set": set})
	return err == nil && result.MatchedCount == 1, err
}

func checkpointAdvanceFilter(filter bson.M, previous delivery.Checkpoint, seq uint64) (bson.M, error) {
	id, err := bson.ObjectIDFromHex(previous.Generation)
	if err != nil || id.IsZero() {
		return nil, delivery.ErrLinkChanged
	}
	if previous.Seeded && seq <= previous.Seq {
		return nil, nil
	}
	filter["_id"] = id
	if previous.Seeded {
		filter["delivered_seq"] = previous.Seq
	} else {
		filter["delivered_seq"] = bson.M{"$exists": false}
	}
	return filter, nil
}

func mattermostLinkFilter(link mattermost.Link) bson.M {
	return bson.M{"instance": link.Instance, "channel_id": link.ChannelID, "conversation_id": link.ConversationID}
}

func mattermostGenerationFilter(link mattermost.Link, generation string) (bson.M, error) {
	id, err := bson.ObjectIDFromHex(generation)
	if err != nil || id.IsZero() {
		return nil, delivery.ErrLinkChanged
	}
	filter := mattermostLinkFilter(link)
	filter["_id"] = id
	return filter, nil
}

func (s *Store) MattermostInputPosition(ctx context.Context, link mattermost.Link, generation string) (*mattermost.InputPosition, error) {
	filter, err := mattermostGenerationFilter(link, generation)
	if err != nil {
		return nil, err
	}
	var record struct {
		ReadPosition *mattermost.InputPosition `bson:"read_position"`
	}
	err = s.database.Collection(MattermostLinksCollection).FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"read_position": 1})).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = delivery.ErrLinkChanged
	}
	return record.ReadPosition, err
}

func (s *Store) AdvanceMattermostInputPosition(ctx context.Context, link mattermost.Link, generation string,
	previous *mattermost.InputPosition, next mattermost.InputPosition) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter, err := mattermostGenerationFilter(link, generation)
	if err != nil {
		return false, err
	}
	if previous == nil {
		filter["read_position"] = bson.M{"$exists": false}
	} else {
		if next.CreateAt < previous.CreateAt || next.CreateAt == previous.CreateAt && next.PostID <= previous.PostID {
			return false, nil
		}
		filter["read_position.create_at"] = previous.CreateAt
		filter["read_position.post_id"] = previous.PostID
		filter["read_position.after"] = previous.After
	}
	result, err := s.database.Collection(MattermostLinksCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"read_position": next}})
	return err == nil && result.MatchedCount == 1, err
}

// MattermostCreatedRooms finds accepted creates that can still be linked.
func (s *Store) MattermostCreatedRooms(ctx context.Context, owner string, binding conversation.MattermostBinding, channelID string) ([]mattermost.Link, error) {
	filter := bson.M{
		"owner_id":                     owner,
		"status":                       bson.M{"$in": bson.A{conversation.StatusProvisioning, conversation.StatusActive}},
		"stop_status":                  bson.M{"$in": bson.A{"", nil}},
		"mattermost_origin.instance":   binding.Instance,
		"mattermost_origin.binding_id": binding.BindingID,
		"mattermost_origin.user_id":    binding.UserID,
	}
	if channelID != "" {
		filter["mattermost_origin.channel_id"] = channelID
	}
	cursor, err := s.database.Collection(ConversationsCollection).Find(ctx, filter,
		options.Find().SetProjection(bson.M{"_id": 1, "mattermost_origin.channel_id": 1}).SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var rows []struct {
		ID     string `bson:"_id"`
		Origin struct {
			ChannelID string `bson:"channel_id"`
		} `bson:"mattermost_origin"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	links := make([]mattermost.Link, 0, len(rows))
	for _, row := range rows {
		links = append(links, mattermost.Link{Instance: binding.Instance, ChannelID: row.Origin.ChannelID, ConversationID: row.ID})
	}
	return links, nil
}

func (s *Store) InsertMattermostCreatedLink(ctx context.Context, link mattermost.Link, seq uint64, position mattermost.InputPosition) error {
	return s.insertMattermostLink(ctx, mattermostDeliveryRecord{Link: link, DeliveredSeq: &seq, ReadPosition: &position})
}

func (s *Store) InsertMattermostConnectedLink(ctx context.Context, link mattermost.Link, seq uint64, position mattermost.InputPosition) (string, error) {
	id := bson.NewObjectID()
	err := s.insertMattermostLink(ctx, mattermostDeliveryRecord{ID: id, Link: link, DeliveredSeq: &seq, ReadPosition: &position})
	return id.Hex(), classifyChatInsert(err)
}
