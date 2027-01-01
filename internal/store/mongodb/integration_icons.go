package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const integrationIconsField = "integration_icons"

func integrationIconOwnerPath(owner string) string {
	return integrationIconsField + "." + pairSettingsKey(owner)
}

func (s *Store) IntegrationIconVersions(ctx context.Context, owner string) (map[string]string, error) {
	projection := bson.M{"_id": 0}
	for _, service := range integrationicons.Slots() {
		projection[integrationIconOwnerPath(owner)+"."+service+".version"] = 1
	}
	var document map[string]map[string]map[string]struct {
		Version string `bson:"version"`
	}
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, options.FindOne().SetProjection(projection)).Decode(&document)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	versions := make(map[string]string)
	for service, value := range document[integrationIconsField][pairSettingsKey(owner)] {
		versions[service] = value.Version
	}
	return versions, nil
}

func (s *Store) LoadIntegrationIcon(ctx context.Context, owner, service string) (integrationicons.Image, error) {
	if !integrationicons.ValidSlot(service) {
		return integrationicons.Image{}, integrationicons.ErrFormat
	}
	projection := bson.M{"_id": 0, integrationIconOwnerPath(owner) + "." + service: 1}
	var document map[string]map[string]map[string]integrationicons.Image
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, options.FindOne().SetProjection(projection)).Decode(&document)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return integrationicons.Image{}, err
	}
	return document[integrationIconsField][pairSettingsKey(owner)][service], nil
}

func (s *Store) SaveIntegrationIcon(ctx context.Context, owner, service string, icon integrationicons.Image) error {
	return s.updateIntegrationIcon(ctx, owner, service, "$set", icon)
}

func (s *Store) ResetIntegrationIcon(ctx context.Context, owner, service string) error {
	return s.updateIntegrationIcon(ctx, owner, service, "$unset", "")
}

func (s *Store) updateIntegrationIcon(ctx context.Context, owner, service, operation string, value any) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if !integrationicons.ValidSlot(service) {
		return integrationicons.ErrFormat
	}
	result, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation"}, bson.M{
		operation: bson.M{integrationIconOwnerPath(owner) + "." + service: value},
	})
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	if result.MatchedCount != 1 {
		return mongo.ErrNoDocuments
	}
	return nil
}
