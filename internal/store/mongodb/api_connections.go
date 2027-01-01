package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const APIConnectionsCollection = "api_connections"

func (s *Store) CreateAPIConnection(ctx context.Context, c apiconnections.Connection) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(APIConnectionsCollection).InsertOne(ctx, c)
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	return nil
}
func (s *Store) APIConnection(ctx context.Context, id string) (apiconnections.Connection, error) {
	var c apiconnections.Connection
	err := s.database.Collection(APIConnectionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = apiconnections.ErrNotFound
	}
	return c, err
}
func (s *Store) ListAPIConnections(ctx context.Context) ([]apiconnections.Connection, error) {
	cursor, err := s.database.Collection(APIConnectionsCollection).Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	all := []apiconnections.Connection{}
	err = cursor.All(ctx, &all)
	return all, err
}
func (s *Store) UpdateAPIConnectionCAS(ctx context.Context, c apiconnections.Connection, revision int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(APIConnectionsCollection).ReplaceOne(ctx, bson.M{"_id": c.ID, "revision": revision}, c)
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	if result.MatchedCount == 0 {
		return apiconnections.ErrConflict
	}
	return nil
}
func (s *Store) DeleteAPIConnectionCAS(ctx context.Context, id string, revision int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(APIConnectionsCollection).DeleteOne(ctx, bson.M{"_id": id, "revision": revision})
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	if result.DeletedCount == 0 {
		return apiconnections.ErrConflict
	}
	return nil
}

// Assignments have their own CAS, including Default, and never touch definition,
// build revision, readiness, preparation work, or resolver input.
func (s *Store) UpdateProfileAPIConnectionsCAS(ctx context.Context, owner, id string, revision int64, ids []string) (environment.Profile, error) {
	if err := s.checkMutation(); err != nil {
		return environment.Profile{}, err
	}
	if revision < 0 || apiconnections.ValidateAssignments(ids) != nil {
		return environment.Profile{}, apiconnections.ErrInvalid
	}
	if id == environment.DefaultProfileID {
		owner = defaultProfileOwner
	}
	if ids == nil {
		ids = []string{}
	}
	filter := bson.M{"_id": id, "owner_id": owner, "active": true, "api_connections_revision": revision}
	if revision == 0 {
		filter["api_connections_revision"] = bson.M{"$in": bson.A{nil, 0}}
	}
	var profile environment.Profile
	err := s.profileCollection().FindOneAndUpdate(ctx, filter, bson.M{"$set": bson.M{"api_connection_ids": ids, "api_connections_updated_at": time.Now().UTC()}, "$inc": bson.M{"api_connections_revision": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&profile)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	if err != nil {
		return environment.Profile{}, &writeoutcome.UnconfirmedError{Err: err}
	}
	return profile, nil
}
func apiConnectionValidator() bson.M {
	return jsonSchema([]string{"name", "base_url", "documentation", "token_ciphertext", "revision", "created_at", "updated_at"}, bson.M{
		"_id":  bson.M{"bsonType": "string", "pattern": "^api-[a-f0-9]{32}$"},
		"name": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 80}, "base_url": bson.M{"bsonType": "string", "maxLength": 2048}, "documentation": bson.M{"bsonType": "string", "maxLength": apiconnections.MaxDocumentationBytes}, "token_ciphertext": bson.M{"bsonType": "binData"}, "revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "created_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"}})
}
