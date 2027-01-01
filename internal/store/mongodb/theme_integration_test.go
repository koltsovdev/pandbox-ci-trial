//go:build integration

package mongodb

import (
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestOwnerThemeCASAndRollback(t *testing.T) {
	store, _ := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with-$characters"
	dark := installation.ThemeSettings{Theme: installation.DarkTheme}
	if got, err := store.LoadTheme(ctx, owner); err != nil || got != dark {
		t.Fatalf("default theme = %+v: %v", got, err)
	}
	if _, err := store.SaveTheme(ctx, owner, 0, "system", ""); !errors.Is(err, installation.ErrInvalidTheme) {
		t.Fatalf("invalid theme = %v", err)
	}
	light := installation.ThemeSettings{Theme: installation.LightTheme, Revision: 1}
	if got, err := store.SaveTheme(ctx, owner, 0, light.Theme, ""); err != nil || got != light {
		t.Fatalf("first save = %+v: %v", got, err)
	}
	if _, err := store.SaveTheme(ctx, owner, 0, dark.Theme, installation.SandboxNameText); !errors.Is(err, installation.ErrThemeConflict) {
		t.Fatalf("stale theme save = %v", err)
	}
	if got, err := store.LoadTheme(ctx, "another"); err != nil || got != dark {
		t.Fatalf("another owner's theme = %+v: %v", got, err)
	}
	if _, err := store.SaveTimeZone(ctx, owner, 0, "Europe/Berlin"); err != nil {
		t.Fatal(err)
	}
	pair := seedRetiredPairSettings(t, store, owner, 900)
	// A theme write must leave a previous release's sidebar preferences intact.
	legacy := bson.M{"revision": int64(1), "view": bson.M{
		"group_by_repository": false, "session_sort": "name", "session_show": "pairs", "hidden_feed_sources": bson.A{"tools"},
	}}
	if ok, err := store.replaceInstallationSetting(ctx, viewSettingsField+"."+pairSettingsKey(owner), 0, legacy); err != nil || !ok {
		t.Fatalf("seed legacy view: %v, %v", ok, err)
	}

	// Exercise the exact independent time-zone write used before theme existed.
	path := "time_zone_settings." + pairSettingsKey(owner)
	filter := bson.M{"_id": "installation", path + ".revision": int64(1)}
	update := bson.M{"$set": bson.M{path: installation.TimeZoneSettings{TimeZone: "UTC", Revision: 2}}}
	result, err := store.database.Collection(InstallationsCollection).UpdateOne(ctx, filter, update)
	if err != nil || result.MatchedCount != 1 {
		t.Fatalf("pre-theme time-zone update = %+v: %v", result, err)
	}
	if got, err := store.LoadTheme(ctx, owner); err != nil || got != light {
		t.Fatalf("theme after old writer = %+v: %v", got, err)
	}
	text := installation.ThemeSettings{Theme: light.Theme, Revision: 2, SandboxNameStyle: installation.SandboxNameText}
	if got, err := store.SaveTheme(ctx, owner, 1, light.Theme, text.SandboxNameStyle); err != nil || got != text {
		t.Fatalf("save text style = %+v: %v", got, err)
	}
	if _, err := store.SaveTheme(ctx, owner, 1, dark.Theme, installation.SandboxNameBadge); !errors.Is(err, installation.ErrThemeConflict) {
		t.Fatalf("stale style save = %v", err)
	}
	text.Theme, text.Revision = dark.Theme, 3
	if got, err := store.SaveTheme(ctx, owner, 2, dark.Theme, ""); err != nil || got != text {
		t.Fatalf("theme-only save = %+v: %v", got, err)
	}
	if got, err := store.LoadTheme(ctx, owner); err != nil || got != text {
		t.Fatalf("persisted text style = %+v: %v", got, err)
	}
	badge := installation.ThemeSettings{Theme: dark.Theme, Revision: 4, SandboxNameStyle: installation.SandboxNameBadge}
	if got, err := store.SaveTheme(ctx, owner, 3, dark.Theme, badge.SandboxNameStyle); err != nil || got != badge {
		t.Fatalf("restore badge style = %+v: %v", got, err)
	}
	if got, err := store.LoadTimeZone(ctx, owner); err != nil || got.TimeZone != "UTC" || got.Revision != 2 {
		t.Fatalf("time zone after saving theme = %+v: %v", got, err)
	}
	assertRetiredPairSettings(t, store, owner, pair)

	settings, err := store.LoadOwnerView(ctx, owner)
	if err != nil || settings.Revision != 1 || settings.View == nil {
		t.Fatalf("load legacy view: %+v, %v", settings, err)
	}
	view := *settings.View
	if view.SessionGroup != "none" || view.SessionOrder != "name" || view.ShowAutomatic || view.CollapsedSections == nil || len(view.CollapsedSections) != 0 {
		t.Fatalf("legacy view defaults: %+v", view)
	}
	view.SessionOrder = "created"
	view.Reconcile(*settings.View)
	if _, err := store.SaveOwnerView(ctx, owner, settings.Revision, view); err != nil {
		t.Fatal(err)
	}
	stored, _, err := loadOwnerInstallationSetting[installation.OwnerViewSettings](ctx, store, viewSettingsField, owner)
	if err != nil || stored.View == nil || stored.View.SessionSort != "activity" || stored.View.SessionOrder != "created" {
		t.Fatalf("stored view = %+v, %v", stored.View, err)
	}
}
