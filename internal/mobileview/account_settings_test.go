package mobileview

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAccountSettingsGolden(t *testing.T) {
	for name, view := range map[string]any{
		"updates": FromReleaseUpdates(publicrelease.Settings{Supported: true, Enabled: true, Revision: 3, InstalledVersion: "v1.9.0",
			Available: &publicrelease.Release{Version: "v1.10.0", NotesURL: "https://example.com/releases/v1.10.0", Command: "sudo python3 -I '/srv/pandbox/public/install.py' update --version 'v1.10.0'"}}),
		"updates_unsupported": FromReleaseUpdates(publicrelease.Settings{}),
		"time_zone":           FromTimeZone(installation.TimeZoneSettings{TimeZone: "Europe/Berlin", Revision: 2}),
		"session_recap":       FromRecapDefault(recap.Setting{Enabled: true, Revision: 1}),
		"sandbox_names": FromSandboxNames(session.NameSetting{Set: "space", Revision: 1}, []session.NameSet{
			{Key: "space", Label: "Space", Examples: []string{"Orion", "Vega"}}, {Key: "cities", Label: "Cities", Examples: []string{"Oslo", "Lima"}}}),
		"git_identity":         FromGitIdentity(installation.GitIdentitySettings{Name: "Example Owner", Email: "owner@example.com", Revision: 4}),
		"git_identity_default": FromGitIdentity(installation.GitIdentitySettings{}),
		"theme":                FromTheme(installation.ThemeSettings{Theme: installation.LightTheme, SandboxNameStyle: installation.SandboxNameText, Revision: 5}),
		"theme_default":        FromTheme(installation.ThemeSettings{Theme: installation.DarkTheme}),
		"close_preferences":    ClosePreferences{DeleteSandboxOnLastTab: true},
	} {
		Golden(t, "testdata", "account_"+name+".json", view)
	}
}
