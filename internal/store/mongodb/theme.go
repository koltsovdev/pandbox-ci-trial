package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
)

const themeSettingsField = "theme_settings"

func (s *Store) LoadTheme(ctx context.Context, owner string) (installation.ThemeSettings, error) {
	if owner == "" {
		return installation.ThemeSettings{}, errors.New("theme settings require an owner")
	}
	settings, exists, err := loadOwnerInstallationSetting[installation.ThemeSettings](ctx, s, themeSettingsField, owner)
	if err != nil {
		return installation.ThemeSettings{}, err
	}
	if exists {
		if !settings.Theme.Valid() || settings.Revision < 1 || (settings.SandboxNameStyle != "" && !settings.SandboxNameStyle.Valid()) {
			return installation.ThemeSettings{}, errors.New("stored theme settings are invalid")
		}
		return settings, nil
	}
	return installation.ThemeSettings{Theme: installation.DarkTheme}, nil
}

func (s *Store) SaveTheme(ctx context.Context, owner string, expected int64, theme installation.Theme, style installation.SandboxNameStyle) (installation.ThemeSettings, error) {
	if err := s.checkMutation(); err != nil {
		return installation.ThemeSettings{}, err
	}
	if owner == "" {
		return installation.ThemeSettings{}, errors.New("theme settings require an owner")
	}
	if !theme.Valid() {
		return installation.ThemeSettings{}, installation.ErrInvalidTheme
	}
	if style != "" && !style.Valid() {
		return installation.ThemeSettings{}, installation.ErrInvalidSandboxNameStyle
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.ThemeSettings{}, installation.ErrThemeConflict
	}
	// A theme-only request preserves the existing name style at its revision.
	if style == "" && expected > 0 {
		current, err := s.LoadTheme(ctx, owner)
		if err != nil {
			return installation.ThemeSettings{}, err
		}
		if current.Revision != expected {
			return installation.ThemeSettings{}, installation.ErrThemeConflict
		}
		style = current.SandboxNameStyle
	}
	settings := installation.ThemeSettings{Theme: theme, Revision: expected + 1, SandboxNameStyle: style}
	matched, err := s.replaceInstallationSetting(ctx, themeSettingsField+"."+pairSettingsKey(owner), expected, settings)
	if err != nil {
		return installation.ThemeSettings{}, err
	}
	if !matched {
		return installation.ThemeSettings{}, installation.ErrThemeConflict
	}
	return settings, nil
}
