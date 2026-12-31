package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
)

// A theme writer from an earlier release replaces its entire owner entry.
const viewSettingsField = "view_settings"

func (s *Store) LoadOwnerView(ctx context.Context, owner string) (installation.OwnerViewSettings, error) {
	if owner == "" {
		return installation.OwnerViewSettings{}, errors.New("view settings require an owner")
	}
	settings, exists, err := loadOwnerInstallationSetting[installation.OwnerViewSettings](ctx, s, viewSettingsField, owner)
	if err != nil {
		return installation.OwnerViewSettings{}, err
	}
	if settings.View != nil {
		view := settings.View.WithDefaults()
		settings.View = &view
	}
	if exists && (settings.Revision < 1 || settings.View == nil || !settings.View.Valid()) {
		return installation.OwnerViewSettings{}, errors.New("stored view settings are invalid")
	}
	return settings, nil
}

func (s *Store) SaveOwnerView(ctx context.Context, owner string, expected int64, view installation.OwnerView) (installation.OwnerViewSettings, error) {
	if err := s.checkMutation(); err != nil {
		return installation.OwnerViewSettings{}, err
	}
	if owner == "" {
		return installation.OwnerViewSettings{}, errors.New("view settings require an owner")
	}
	if !view.Valid() {
		return installation.OwnerViewSettings{}, installation.ErrInvalidOwnerView
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.OwnerViewSettings{}, installation.ErrOwnerViewConflict
	}
	settings := installation.OwnerViewSettings{Revision: expected + 1, View: &view}
	matched, err := s.replaceInstallationSetting(ctx, viewSettingsField+"."+pairSettingsKey(owner), expected, settings)
	if err != nil {
		return installation.OwnerViewSettings{}, err
	}
	if !matched {
		return installation.OwnerViewSettings{}, installation.ErrOwnerViewConflict
	}
	return settings, nil
}
