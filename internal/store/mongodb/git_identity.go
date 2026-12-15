package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/installation"
)

const gitIdentitySettingsField = "git_identity_settings"

// LoadGitIdentity returns the owner's saved Git identity. Nothing saved reads
// as empty settings, whose effective identity is the default.
func (s *Store) LoadGitIdentity(ctx context.Context, owner string) (installation.GitIdentitySettings, error) {
	if owner == "" {
		return installation.GitIdentitySettings{}, errors.New("an owner is required for Git identity settings")
	}
	settings, _, err := loadOwnerInstallationSetting[installation.GitIdentitySettings](ctx, s, gitIdentitySettingsField, owner)
	if err != nil {
		return installation.GitIdentitySettings{}, err
	}
	return settings, nil
}

// SaveGitIdentity stores a trimmed, valid identity, or empty values to return
// to the default, when the saved revision still equals expected.
func (s *Store) SaveGitIdentity(ctx context.Context, owner string, expected int64, name, email string) (installation.GitIdentitySettings, error) {
	if err := s.checkMutation(); err != nil {
		return installation.GitIdentitySettings{}, err
	}
	if owner == "" {
		return installation.GitIdentitySettings{}, errors.New("an owner is required for Git identity settings")
	}
	identity, err := installation.NormalizeGitIdentity(name, email)
	if err != nil {
		return installation.GitIdentitySettings{}, err
	}
	if expected < 0 || expected == math.MaxInt64 {
		return installation.GitIdentitySettings{}, installation.ErrGitIdentityConflict
	}
	path := gitIdentitySettingsField + "." + pairSettingsKey(owner)
	settings := installation.GitIdentitySettings{Name: identity.Name, Email: identity.Email, Revision: expected + 1}
	matched, err := s.replaceInstallationSetting(ctx, path, expected, settings)
	if err != nil {
		return installation.GitIdentitySettings{}, err
	}
	if !matched {
		return installation.GitIdentitySettings{}, installation.ErrGitIdentityConflict
	}
	return settings, nil
}
