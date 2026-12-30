package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/koltsovdev/pandbox/internal/auth"
)

// mobileDeviceValidator checks the types and forms of the stored
// auth.MobileDevice fields; token_hash must be 64 hex, so a bearer value is
// refused there. Like the other validators it does not forbid extra fields.
func mobileDeviceValidator() bson.M {
	long := bson.A{"int", "long"}
	return jsonSchema([]string{"owner_id", "name", "platform", "token_hash", "session_version", "factor_generation", "device_epoch", "factor_kind", "created_at", "expires_at"}, bson.M{
		"_id":               bson.M{"bsonType": "string", "pattern": "^[0-9a-f]{32}$"},
		"owner_id":          bson.M{"bsonType": "string", "minLength": 1},
		"name":              bson.M{"bsonType": "string", "minLength": 1, "maxLength": 256},
		"platform":          bson.M{"enum": bson.A{string(auth.MobilePlatformIOS), string(auth.MobilePlatformMacOS)}},
		"model":             bson.M{"bsonType": "string", "maxLength": 64},
		"os_version":        bson.M{"bsonType": "string", "maxLength": 64},
		"app_version":       bson.M{"bsonType": "string", "maxLength": 64},
		"token_hash":        bson.M{"bsonType": "string", "pattern": "^[0-9a-f]{64}$"},
		"session_version":   bson.M{"bsonType": long, "minimum": 0},
		"factor_generation": bson.M{"bsonType": long, "minimum": 0},
		"device_epoch":      bson.M{"bsonType": "string", "pattern": "^[0-9a-f]{32}$"},
		"factor_kind":       bson.M{"enum": bson.A{string(auth.MobileFactorTOTP), string(auth.MobileFactorRecovery)}},
		"created_at":        bson.M{"bsonType": "date"},
		"expires_at":        bson.M{"bsonType": "date"},
		"last_used_at":      bson.M{"bsonType": "date"},
		"revoked_at":        bson.M{"bsonType": "date"},
		"revoked_reason":    bson.M{"enum": bson.A{string(auth.MobileRevokedSelf), string(auth.MobileRevokedOwner)}},
	})
}

// authCollection reads from the primary and writes with a journaled
// majority acknowledgement, whatever the URI sets: an authorization check
// must not read a secondary that has not yet seen a confirmed revocation or
// password change.
func (s *Store) authCollection(name string) *mongo.Collection {
	journal := true
	return s.database.Collection(name, options.Collection().
		SetWriteConcern(&writeconcern.WriteConcern{W: writeconcern.WCMajority, Journal: &journal}).
		SetReadPreference(readpref.Primary()))
}

func (s *Store) CreateMobileDevice(ctx context.Context, device auth.MobileDevice) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.authCollection(MobileDevicesCollection).InsertOne(ctx, device)
	return err
}

func (s *Store) MobileDeviceByID(ctx context.Context, id string) (auth.MobileDevice, error) {
	var device auth.MobileDevice
	err := s.authCollection(MobileDevicesCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&device)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return auth.MobileDevice{}, fmt.Errorf("%w: %w", auth.ErrNotFound, err)
	}
	return device, err
}

func (s *Store) MobileDevicesForOwner(ctx context.Context, ownerID string, now time.Time) ([]auth.MobileDevice, error) {
	cursor, err := s.authCollection(MobileDevicesCollection).Find(ctx,
		bson.M{"owner_id": ownerID, "expires_at": bson.M{"$gt": now}, "revoked_at": bson.M{"$exists": false}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	devices := []auth.MobileDevice{}
	if err := cursor.All(ctx, &devices); err != nil {
		return nil, err
	}
	return devices, nil
}

func (s *Store) RevokeMobileDevice(ctx context.Context, ownerID, id string, at time.Time, reason auth.MobileRevocation) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.authCollection(MobileDevicesCollection).UpdateOne(ctx,
		bson.M{"_id": id, "owner_id": ownerID, "revoked_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"revoked_at": at, "revoked_reason": reason}})
	return err
}

// TouchMobileDevice records informational last use; no check reads it, so
// it writes with a plain acknowledgement rather than through authCollection.
func (s *Store) TouchMobileDevice(ctx context.Context, id string, now, staleBefore time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	collection := s.database.Collection(MobileDevicesCollection, options.Collection().SetWriteConcern(&writeconcern.WriteConcern{W: 1}))
	_, err := collection.UpdateOne(ctx,
		bson.M{"_id": id, "revoked_at": bson.M{"$exists": false}, "expires_at": bson.M{"$gt": now},
			"$or": bson.A{bson.M{"last_used_at": bson.M{"$exists": false}}, bson.M{"last_used_at": bson.M{"$lt": staleBefore}}}},
		bson.M{"$set": bson.M{"last_used_at": now}})
	return err
}
