package mongodb

import (
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// A rollback build can advance delivered_seq while leaving this field in
// place. Give it its own stamp so a later reader can reject that snapshot.
type mattermostOutputThreads struct {
	Seq     uint64                   `bson:"seq"`
	Threads mattermost.OutputThreads `bson:"threads"`
}

func mattermostOutputThreadsSchema() bson.M {
	text := bson.M{"bsonType": "string"}
	thread := bson.M{"bsonType": "object", "properties": bson.M{
		"root_id": text, "turn_open": bson.M{"bsonType": "bool"}, "turn_id": text, "execution_id": text,
		"generation": bson.M{"bsonType": bson.A{"int", "long"}},
	}}
	return bson.M{"bsonType": "object", "required": bson.A{"seq", "threads"}, "properties": bson.M{
		"seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		"threads": bson.M{"bsonType": "object", "required": bson.A{"bot_id", "owner_id", "primary", "peer"}, "properties": bson.M{
			"bot_id": text, "owner_id": text, "primary": thread, "peer": thread,
		}},
	}}
}
