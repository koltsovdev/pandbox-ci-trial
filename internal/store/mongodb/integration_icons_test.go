//go:build integration

package mongodb

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
)

func TestIntegrationIconsMongoSlotsAndRollback(t *testing.T) {
	store, _ := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with-$characters"
	makeIcon := func(value uint8) integrationicons.Image {
		t.Helper()
		image := image.NewNRGBA(image.Rect(0, 0, 2, 1))
		image.SetNRGBA(0, 0, color.NRGBA{R: value, A: 255})
		var source bytes.Buffer
		if err := png.Encode(&source, image); err != nil {
			t.Fatal(err)
		}
		icon, err := integrationicons.Normalize(source.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return icon
	}
	claude, github, avatar := makeIcon(80), makeIcon(200), makeIcon(120)
	results := make(chan error, 3)
	go func() { results <- store.SaveIntegrationIcon(ctx, owner, "claude", claude) }()
	go func() { results <- store.SaveIntegrationIcon(ctx, owner, "github", github) }()
	go func() { results <- store.SaveIntegrationIcon(ctx, owner, integrationicons.OwnerAvatar, avatar) }()
	for range 3 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]integrationicons.Image{"claude": claude, "github": github, integrationicons.OwnerAvatar: avatar}
	check := func() {
		t.Helper()
		versions, err := store.IntegrationIconVersions(ctx, owner)
		if err != nil || len(versions) != len(want) {
			t.Fatalf("projected versions: %v %v", versions, err)
		}
		for service, expected := range want {
			actual, err := store.LoadIntegrationIcon(ctx, owner, service)
			if err != nil || !bytes.Equal(actual.PNG, expected.PNG) || actual.Version != expected.Version || versions[service] != expected.Version {
				t.Fatalf("wrong %s slot: %v", service, err)
			}
		}
	}
	check()
	// The previous installation validator accepts this document, and its
	// existing theme read and field-level write preserve the icon slots.
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	theme, err := store.LoadTheme(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveTheme(ctx, owner, theme.Revision, installation.LightTheme, "")
	if err != nil || saved.Theme != installation.LightTheme {
		t.Fatalf("previous theme write: %+v %v", saved, err)
	}
	check()
	for _, slot := range []string{"claude", integrationicons.OwnerAvatar} {
		if other, err := store.LoadIntegrationIcon(ctx, "another-owner", slot); err != nil || len(other.PNG) != 0 {
			t.Fatalf("another owner's %s icon: %v", slot, err)
		}
	}
	for range 2 {
		if err := store.ResetIntegrationIcon(ctx, owner, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	delete(want, "claude")
	check()
	if err := store.ResetIntegrationIcon(ctx, owner, integrationicons.OwnerAvatar); err != nil {
		t.Fatal(err)
	}
	delete(want, integrationicons.OwnerAvatar)
	check()
}
