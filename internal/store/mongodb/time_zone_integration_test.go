//go:build integration

package mongodb

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestOwnerTimeZoneCASAndRollback(t *testing.T) {
	store, uri := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with.special-$characters"
	defaultSettings := installation.TimeZoneSettings{TimeZone: "UTC"}
	if got, err := store.LoadTimeZone(ctx, owner); err != nil || got != defaultSettings {
		t.Fatalf("default settings = %+v: %v", got, err)
	}
	count, err := store.database.Collection(InstallationsCollection).CountDocuments(ctx, bson.M{timeZoneSettingsField: bson.M{"$exists": true}})
	if err != nil || count != 0 {
		t.Fatalf("default read wrote settings: count = %d: %v", count, err)
	}
	expected := installation.TimeZoneSettings{TimeZone: "Europe/Berlin", Revision: 1}
	if got, err := store.SaveTimeZone(ctx, owner, 0, expected.TimeZone); err != nil || got != expected {
		t.Fatalf("first save = %+v: %v", got, err)
	}
	if _, err := store.SaveTimeZone(ctx, owner, 0, "UTC"); !errors.Is(err, installation.ErrTimeZoneConflict) {
		t.Fatalf("stale save = %v", err)
	}
	if got, err := store.LoadTimeZone(ctx, "another"); err != nil || got != defaultSettings {
		t.Fatalf("another owner's settings = %+v: %v", got, err)
	}
	if _, err := store.SaveTimeZone(ctx, "another", 0, "America/New_York"); err != nil {
		t.Fatal(err)
	}

	// Reopen with the initialization and Pair write used by the previous release.
	previous, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = previous.Close(context.Background()) })
	if err := previous.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	pair := seedRetiredPairSettings(t, previous, owner, 60)
	if got, err := store.LoadTimeZone(ctx, owner); err != nil || got != expected {
		t.Fatalf("time zone after previous release writes = %+v: %v", got, err)
	}
	expected = installation.TimeZoneSettings{TimeZone: "UTC", Revision: 2}
	if got, err := store.SaveTimeZone(ctx, owner, 1, expected.TimeZone); err != nil || got != expected {
		t.Fatalf("revisioned save = %+v: %v", got, err)
	}
	assertRetiredPairSettings(t, store, owner, pair)
}
