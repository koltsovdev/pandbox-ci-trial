package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/session"
)

const sandboxNamesField = "sandbox_names"

func (s *Store) LoadSandboxNames(ctx context.Context, owner string) (session.NameSetting, error) {
	if owner == "" {
		return session.NameSetting{}, errors.New("sandbox names require an owner")
	}
	setting, saved, err := loadOwnerInstallationSetting[session.NameSetting](ctx, s, sandboxNamesField, owner)
	if err == nil && !saved {
		setting.Set = session.DefaultNameSet
	}
	return setting, err
}

// SaveSandboxNames applies to the next creation; no sandbox is renamed.
func (s *Store) SaveSandboxNames(ctx context.Context, owner string, expected int64, set string) (session.NameSetting, error) {
	if !session.KnownNameSet(set) {
		return session.NameSetting{}, session.ErrUnknownNameSet
	}
	if owner == "" || expected < 0 || expected == math.MaxInt64 {
		return session.NameSetting{}, session.ErrNameSettingConflict
	}
	if err := s.checkMutation(); err != nil {
		return session.NameSetting{}, err
	}
	setting := session.NameSetting{Set: set, Revision: expected + 1}
	matched, err := s.replaceInstallationSetting(ctx, sandboxNamesField+"."+pairSettingsKey(owner), expected, setting)
	if err != nil {
		return session.NameSetting{}, err
	}
	if !matched {
		return session.NameSetting{}, session.ErrNameSettingConflict
	}
	return setting, nil
}
