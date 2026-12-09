package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/recap"
)

const recapDefaultField = "recap_defaults"

func (s *Store) LoadRecapDefault(ctx context.Context, owner string) (recap.Setting, error) {
	if owner == "" {
		return recap.Setting{}, errors.New("recap defaults require an owner")
	}
	setting, _, err := loadOwnerInstallationSetting[recap.Setting](ctx, s, recapDefaultField, owner)
	return setting, err
}

func (s *Store) SaveRecapDefault(ctx context.Context, owner string, expected int64, enabled bool) (recap.Setting, error) {
	if err := s.checkMutation(); err != nil {
		return recap.Setting{}, err
	}
	if owner == "" || expected < 0 || expected == math.MaxInt64 {
		return recap.Setting{}, recap.ErrRevisionConflict
	}
	setting := recap.Setting{Enabled: enabled, Revision: expected + 1}
	matched, err := s.replaceInstallationSetting(ctx, recapDefaultField+"."+pairSettingsKey(owner), expected, setting)
	if err != nil {
		return recap.Setting{}, err
	}
	if !matched {
		return recap.Setting{}, recap.ErrRevisionConflict
	}
	return setting, nil
}
