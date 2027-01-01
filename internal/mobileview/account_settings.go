package mobileview

import (
	"slices"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

// The settings of the Account page. A device reads and changes them with the
// routes of the browser; a field added there for the browser does not reach a
// device until it is added here.

// ReleaseUpdates is the check for new versions. It installs nothing: Command
// is the text the owner runs on the server.
type ReleaseUpdates struct {
	Supported        bool              `json:"supported"`
	Enabled          bool              `json:"enabled"`
	Revision         int64             `json:"revision"`
	InstalledVersion string            `json:"installed_version,omitempty"`
	Available        *AvailableRelease `json:"available,omitempty"`
}

type AvailableRelease struct {
	Version  string `json:"version"`
	NotesURL string `json:"notes_url"`
	Command  string `json:"command"`
}

func FromReleaseUpdates(settings publicrelease.Settings) ReleaseUpdates {
	view := ReleaseUpdates{Supported: settings.Supported, Enabled: settings.Enabled, Revision: settings.Revision, InstalledVersion: settings.InstalledVersion}
	if release := settings.Available; release != nil {
		view.Available = &AvailableRelease{Version: release.Version, NotesURL: release.NotesURL, Command: release.Command}
	}
	return view
}

type TimeZone struct {
	TimeZone string `json:"time_zone"`
	Revision int64  `json:"revision"`
}

func FromTimeZone(settings installation.TimeZoneSettings) TimeZone {
	return TimeZone{TimeZone: settings.TimeZone, Revision: settings.Revision}
}

type RecapDefault struct {
	Enabled  bool  `json:"recap_enabled"`
	Revision int64 `json:"revision"`
}

func FromRecapDefault(setting recap.Setting) RecapDefault {
	return RecapDefault{Enabled: setting.Enabled, Revision: setting.Revision}
}

type SandboxNames struct {
	Set      string           `json:"set"`
	Revision int64            `json:"revision"`
	Sets     []SandboxNameSet `json:"sets"`
}

type SandboxNameSet struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Examples []string `json:"examples"`
}

func FromSandboxNames(setting session.NameSetting, sets []session.NameSet) SandboxNames {
	view := SandboxNames{Set: setting.Set, Revision: setting.Revision, Sets: make([]SandboxNameSet, 0, len(sets))}
	for _, set := range sets {
		view.Sets = append(view.Sets, SandboxNameSet{Key: set.Key, Label: set.Label, Examples: slices.Clone(set.Examples)})
	}
	return view
}

// GitIdentity has an empty name and email while the default applies.
type GitIdentity struct {
	Name     string             `json:"name"`
	Email    string             `json:"email"`
	Revision int64              `json:"revision"`
	Default  GitIdentityDefault `json:"default"`
}

type GitIdentityDefault struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func FromGitIdentity(settings installation.GitIdentitySettings) GitIdentity {
	standard := installation.DefaultGitIdentity()
	return GitIdentity{Name: settings.Name, Email: settings.Email, Revision: settings.Revision,
		Default: GitIdentityDefault{Name: standard.Name, Email: standard.Email}}
}

// Theme is the browser's appearance. A device shows only the style of the
// sandbox names, badge when absent, and returns the theme as it read it.
type Theme struct {
	Theme            string `json:"theme"`
	SandboxNameStyle string `json:"sandbox_name_style,omitempty"`
	Revision         int64  `json:"revision"`
}

func FromTheme(settings installation.ThemeSettings) Theme {
	return Theme{Theme: string(settings.Theme), SandboxNameStyle: string(settings.SandboxNameStyle), Revision: settings.Revision}
}

// ClosePreferences has no revision: the last change stays.
type ClosePreferences struct {
	DeleteSandboxOnLastTab bool `json:"delete_sandbox_on_last_tab"`
}
