package mongodb

import (
	"context"
	"errors"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const resourcePoolField = "resource_pool"

// LoadResourcePool reads the installation's pool parent. The record stays
// across normal updates with the installation document.
func (s *Store) LoadResourcePool(ctx context.Context) (appRuntime.ResourcePoolRecord, error) {
	var document struct {
		Pool appRuntime.ResourcePoolRecord `bson:"resource_pool"`
	}
	projection := options.FindOne().SetProjection(bson.M{resourcePoolField: 1, "_id": 0})
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, projection).Decode(&document)
	return document.Pool, err
}

// SaveResourcePoolCAS writes the next record: a valid parent ID and exactly
// the following revision, so a stored record is never replaced by a first one.
func (s *Store) SaveResourcePoolCAS(ctx context.Context, expected int64, record appRuntime.ResourcePoolRecord) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if _, err := record.CgroupParent(); err != nil || expected < 0 || record.Revision != expected+1 {
		return false, errors.New("invalid sandbox pool record")
	}
	return s.replaceInstallationSetting(ctx, resourcePoolField, expected, record)
}

var _ appRuntime.ResourcePoolRepository = (*Store)(nil)
