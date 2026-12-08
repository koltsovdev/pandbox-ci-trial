package mongodb

import (
	"context"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const workspaceLimitsField = "workspace_limits"

func (s *Store) LoadWorkspaceLimits(ctx context.Context) (appRuntime.WorkspaceLimitSettings, error) {
	var document struct {
		Limits appRuntime.WorkspaceLimitSettings `bson:"workspace_limits"`
	}
	projection := options.FindOne().SetProjection(bson.M{workspaceLimitsField: 1, "_id": 0})
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, projection).Decode(&document)
	return document.Limits, err
}

func (s *Store) SaveWorkspaceLimitsCAS(ctx context.Context, expected int64, settings appRuntime.WorkspaceLimitSettings) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	return s.replaceInstallationSetting(ctx, workspaceLimitsField, expected, settings)
}
