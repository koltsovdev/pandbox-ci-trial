//go:build integration

package mongodb

import (
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestOwnerGitIdentityCASValidationAndClearing(t *testing.T) {
	store, _ := providerMongoStore(t)
	ctx := t.Context()
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with.special-$characters"
	if got, err := store.LoadGitIdentity(ctx, owner); err != nil || got != (installation.GitIdentitySettings{}) || got.Effective() != installation.DefaultGitIdentity() {
		t.Fatalf("default settings = %+v: %v", got, err)
	}
	count, err := store.database.Collection(InstallationsCollection).CountDocuments(ctx, bson.M{gitIdentitySettingsField: bson.M{"$exists": true}})
	if err != nil || count != 0 {
		t.Fatalf("default read wrote settings: count = %d: %v", count, err)
	}
	if _, err := store.SaveGitIdentity(ctx, owner, 0, "Ana", ""); !errors.Is(err, installation.ErrInvalidGitIdentity) {
		t.Fatalf("half identity = %v", err)
	}
	expected := installation.GitIdentitySettings{Name: "Claude Code via Pandbox", Email: "bot@example.com", Revision: 1}
	if got, err := store.SaveGitIdentity(ctx, owner, 0, " Claude Code via Pandbox ", "bot@example.com "); err != nil || got != expected {
		t.Fatalf("first save = %+v: %v", got, err)
	}
	if got, err := store.LoadGitIdentity(ctx, owner); err != nil || got != expected {
		t.Fatalf("saved = %+v: %v", got, err)
	}
	if _, err := store.SaveGitIdentity(ctx, owner, 0, "Other", "other@example.com"); !errors.Is(err, installation.ErrGitIdentityConflict) {
		t.Fatalf("stale save = %v", err)
	}
	if got, err := store.LoadGitIdentity(ctx, "another"); err != nil || got != (installation.GitIdentitySettings{}) {
		t.Fatalf("another owner's settings = %+v: %v", got, err)
	}
	cleared := installation.GitIdentitySettings{Revision: 2}
	if got, err := store.SaveGitIdentity(ctx, owner, 1, "", ""); err != nil || got != cleared || got.Effective() != installation.DefaultGitIdentity() {
		t.Fatalf("cleared = %+v: %v", got, err)
	}
	if got, err := store.LoadGitIdentity(ctx, owner); err != nil || got != cleared {
		t.Fatalf("after clearing = %+v: %v", got, err)
	}
}
