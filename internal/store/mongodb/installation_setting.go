package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Read only the requested owner entry from an installation setting.
func loadOwnerInstallationSetting[T any](ctx context.Context, s *Store, field, owner string) (T, bool, error) {
	key := pairSettingsKey(owner)
	projection := options.FindOne().SetProjection(bson.M{field + "." + key: 1, "_id": 0})
	var document map[string]map[string]T
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, projection).Decode(&document)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		var empty T
		return empty, false, err
	}
	value, exists := document[field][key]
	return value, exists, nil
}

// Each installation setting owns its path and revision. An error means that
// the write was attempted and its result is not known.
func (s *Store) replaceInstallationSetting(ctx context.Context, path string, expected int64, value any) (bool, error) {
	filter := bson.M{"_id": "installation", path + ".revision": expected}
	if expected == 0 {
		filter = bson.M{"_id": "installation", path: bson.M{"$exists": false}}
	}
	result, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{path: value}})
	if err != nil {
		return false, &writeoutcome.UnconfirmedError{Err: err}
	}
	return result.MatchedCount == 1, nil
}
