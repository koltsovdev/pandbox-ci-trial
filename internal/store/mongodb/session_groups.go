package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const sessionGroupsField = "session_groups"

func (s *Store) LoadSessionGroups(ctx context.Context, owner string) (installation.SessionGroupSettings, error) {
	if owner == "" {
		return installation.SessionGroupSettings{}, errors.New("session groups require an owner")
	}
	settings, exists, err := loadOwnerInstallationSetting[installation.SessionGroupSettings](ctx, s, sessionGroupsField, owner)
	if err != nil {
		return installation.SessionGroupSettings{}, err
	}
	if !exists {
		return installation.SessionGroupSettings{Groups: []installation.SessionGroup{}}, nil
	}
	if settings.Revision < 1 || installation.NormalizeSessionGroups(settings.Groups) != nil {
		return installation.SessionGroupSettings{}, errors.New("stored session groups are invalid")
	}
	return settings, nil
}

func (s *Store) SaveSessionGroups(ctx context.Context, owner string, expected int64, groups []installation.SessionGroup) (installation.SessionGroupSettings, error) {
	if err := s.checkMutation(); err != nil {
		return installation.SessionGroupSettings{}, err
	}
	if owner == "" {
		return installation.SessionGroupSettings{}, errors.New("session groups require an owner")
	}
	if err := installation.NormalizeSessionGroups(groups); err != nil {
		return installation.SessionGroupSettings{}, err
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.SessionGroupSettings{}, installation.ErrSessionGroupsConflict
	}
	settings := installation.SessionGroupSettings{Revision: expected + 1, Groups: groups}
	matched, err := s.replaceInstallationSetting(ctx, sessionGroupsField+"."+pairSettingsKey(owner), expected, settings)
	if err != nil {
		return installation.SessionGroupSettings{}, err
	}
	if !matched {
		return installation.SessionGroupSettings{}, installation.ErrSessionGroupsConflict
	}
	return settings, nil
}

// Group membership survives a pending deletion until it actually completes.
func (s *Store) GroupableSessionIDs(ctx context.Context, owner string) ([]string, error) {
	filter := bson.M{"owner_id": owner, "status": bson.M{"$ne": session.StateDeleted}}
	var ids []string
	err := s.database.Collection(SessionsCollection).Distinct(ctx, "_id", filter).Decode(&ids)
	return ids, err
}
