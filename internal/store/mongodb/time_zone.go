package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
)

const timeZoneSettingsField = "time_zone_settings"

func (s *Store) LoadTimeZone(ctx context.Context, owner string) (installation.TimeZoneSettings, error) {
	if owner == "" {
		return installation.TimeZoneSettings{}, errors.New("time zone settings require an owner")
	}
	settings, exists, err := loadOwnerInstallationSetting[installation.TimeZoneSettings](ctx, s, timeZoneSettingsField, owner)
	if err != nil {
		return installation.TimeZoneSettings{}, err
	}
	if exists {
		return settings, nil
	}
	return installation.TimeZoneSettings{TimeZone: "UTC"}, nil
}

func (s *Store) SaveTimeZone(ctx context.Context, owner string, expected int64, name string) (installation.TimeZoneSettings, error) {
	if err := s.checkMutation(); err != nil {
		return installation.TimeZoneSettings{}, err
	}
	if owner == "" {
		return installation.TimeZoneSettings{}, errors.New("time zone settings require an owner")
	}
	if err := installation.ValidateTimeZone(name); err != nil {
		return installation.TimeZoneSettings{}, err
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.TimeZoneSettings{}, installation.ErrTimeZoneConflict
	}
	path := timeZoneSettingsField + "." + pairSettingsKey(owner)
	settings := installation.TimeZoneSettings{TimeZone: name, Revision: expected + 1}
	matched, err := s.replaceInstallationSetting(ctx, path, expected, settings)
	if err != nil {
		return installation.TimeZoneSettings{}, err
	}
	if !matched {
		return installation.TimeZoneSettings{}, installation.ErrTimeZoneConflict
	}
	return settings, nil
}
