//go:build integration

package mongodb

import (
	"errors"
	"reflect"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestOwnerViewCASAndRollback(t *testing.T) {
	store, _ := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with-$characters"
	// This is the complete owner theme record and replacement used before view settings existed.
	type legacyTheme struct {
		Theme    installation.Theme `bson:"theme"`
		Revision int64              `bson:"revision"`
	}
	writeLegacyTheme := func(expected int64, theme installation.Theme) {
		t.Helper()
		path := themeSettingsField + "." + pairSettingsKey(owner)
		matched, err := store.replaceInstallationSetting(ctx, path, expected, legacyTheme{theme, expected + 1})
		if err != nil || !matched {
			t.Fatalf("old theme write (revision %d) = %t, %v", expected, matched, err)
		}
	}
	writeLegacyTheme(0, installation.DarkTheme)
	if got, err := store.LoadOwnerView(ctx, owner); err != nil || got.Revision != 0 || got.View != nil {
		t.Fatalf("view of old account = %+v, %v", got, err)
	}

	view := installation.OwnerView{
		HiddenFeedSources: []string{"peers", "tools"}, GroupByRepository: false,
		SessionSort: "name", SessionShow: "pairs",
	}
	wanted := installation.OwnerViewSettings{View: &view, Revision: 1}
	if got, err := store.SaveOwnerView(ctx, owner, 0, view); err != nil || !reflect.DeepEqual(got, wanted) {
		t.Fatalf("saved view = %+v, %v", got, err)
	}
	if _, err := store.SaveOwnerView(ctx, owner, 0, view); !errors.Is(err, installation.ErrOwnerViewConflict) {
		t.Fatalf("stale view save = %v", err)
	}
	if got, err := store.LoadOwnerView(ctx, "another"); err != nil || got.Revision != 0 || got.View != nil {
		t.Fatalf("another owner's view = %+v, %v", got, err)
	}
	if got, found, err := loadOwnerInstallationSetting[legacyTheme](ctx, store, themeSettingsField, owner); err != nil || !found || got.Theme != installation.DarkTheme || got.Revision != 1 {
		t.Fatalf("old theme reader after view write = %+v, %t, %v", got, found, err)
	}
	writeLegacyTheme(1, installation.LightTheme)
	if got, err := store.LoadOwnerView(ctx, owner); err != nil || !reflect.DeepEqual(got, wanted) {
		t.Fatalf("view after old theme write = %+v, %v", got, err)
	}
}
