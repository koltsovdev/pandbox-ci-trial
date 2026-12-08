package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
)

const releaseUpdateField = "release_update_settings"

func (s *Store) LoadReleaseUpdatePreference(ctx context.Context, owner string) (installation.ReleaseUpdatePreference, error) {
	if owner == "" {
		return installation.ReleaseUpdatePreference{}, errors.New("release update settings require an owner")
	}
	preference, exists, err := loadOwnerInstallationSetting[installation.ReleaseUpdatePreference](ctx, s, releaseUpdateField, owner)
	if err != nil {
		return installation.ReleaseUpdatePreference{}, err
	}
	if !exists {
		return installation.ReleaseUpdatePreference{Enabled: true}, nil
	}
	if preference.Revision < 1 {
		return installation.ReleaseUpdatePreference{}, errors.New("stored release update settings are invalid")
	}
	return preference, nil
}

func (s *Store) SaveReleaseUpdatePreference(ctx context.Context, owner string, expected int64, enabled bool) (installation.ReleaseUpdatePreference, error) {
	if err := s.checkMutation(); err != nil {
		return installation.ReleaseUpdatePreference{}, err
	}
	if owner == "" {
		return installation.ReleaseUpdatePreference{}, errors.New("release update settings require an owner")
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.ReleaseUpdatePreference{}, installation.ErrReleaseUpdatePreferenceConflict
	}
	preference := installation.ReleaseUpdatePreference{Enabled: enabled, Revision: expected + 1}
	matched, err := s.replaceInstallationSetting(ctx, releaseUpdateField+"."+pairSettingsKey(owner), expected, preference)
	if err != nil {
		return installation.ReleaseUpdatePreference{}, err
	}
	if !matched {
		return installation.ReleaseUpdatePreference{}, installation.ErrReleaseUpdatePreferenceConflict
	}
	return preference, nil
}
