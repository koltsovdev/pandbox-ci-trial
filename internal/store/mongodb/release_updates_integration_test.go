//go:build integration

package mongodb

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestReleaseUpdatePreferencePersists(t *testing.T) {
	store, uri := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with-$characters"
	enabled := installation.ReleaseUpdatePreference{Enabled: true}
	if got, err := store.LoadReleaseUpdatePreference(ctx, owner); err != nil || got != enabled {
		t.Fatalf("default preference = %+v, %v", got, err)
	}
	disabled := installation.ReleaseUpdatePreference{Revision: 1}
	if got, err := store.SaveReleaseUpdatePreference(ctx, owner, 0, false); err != nil || got != disabled {
		t.Fatalf("first save = %+v, %v", got, err)
	}
	if _, err := store.SaveReleaseUpdatePreference(ctx, owner, 0, true); !errors.Is(err, installation.ErrReleaseUpdatePreferenceConflict) {
		t.Fatalf("stale save = %v", err)
	}
	reopened, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	if got, err := reopened.LoadReleaseUpdatePreference(ctx, owner); err != nil || got != disabled {
		t.Fatalf("persisted preference = %+v, %v", got, err)
	}
	if got, err := reopened.LoadReleaseUpdatePreference(ctx, "another"); err != nil || got != enabled {
		t.Fatalf("another owner's preference = %+v, %v", got, err)
	}
}
