package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Store) CompareAndSetSessionMessenger(ctx context.Context, ownerID, id string, from, to session.MessengerMode, revision int64, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if !from.Known() || !to.Known() || !from.Enabled() && !to.Enabled() {
		return false, session.ErrInvalidInput
	}
	filter := bson.M{"_id": id, "owner_id": ownerID, "status": bson.M{"$nin": bson.A{session.StateDeleted, session.StateDeleting}},
		"lifecycle.pending_delete": bson.M{"$exists": false}, "lifecycle.delete": bson.M{"$exists": false}}
	if revision == 0 {
		filter["view_revision"] = bson.M{"$in": bson.A{nil, int64(0)}}
	} else {
		filter["view_revision"] = revision
	}
	set := bson.M{"updated_at": now}
	update := bson.M{"$set": set, "$inc": bson.M{"view_revision": 1}}
	switch from {
	case session.MessengerAll:
		filter["messenger"], filter["messenger_scope"] = true, bson.M{"$in": bson.A{nil, ""}}
	case session.MessengerProject:
		filter["messenger"], filter["messenger_scope"] = bson.M{"$ne": true}, string(from)
	default:
		filter["messenger"], filter["messenger_scope"] = bson.M{"$ne": true}, bson.M{"$in": bson.A{nil, ""}}
	}
	switch {
	case from == to:
	case to == session.MessengerProject:
		filter["repository_id"] = bson.M{"$exists": true, "$nin": bson.A{nil, ""}}
		set["messenger_scope"] = string(to)
		update["$unset"] = bson.M{"messenger": ""}
	case to == session.MessengerAll:
		set["messenger"] = true
		update["$unset"] = bson.M{"messenger_scope": ""}
	default:
		// Off is stored as a sandbox created without the messenger.
		update["$unset"] = bson.M{"messenger": "", "messenger_scope": ""}
	}
	result, err := s.lifecycleCollection().UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}
