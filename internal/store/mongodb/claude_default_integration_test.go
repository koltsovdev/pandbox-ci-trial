//go:build integration

package mongodb

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/environment"
	"go.mongodb.org/mongo-driver/v2/bson"
	"os"
	"slices"
	"testing"
)

func TestDefaultClaudeMigrationIsIdempotent(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		t.Skip("MONGO_TEST_URI required")
	}
	uri, name := isolatedIntegrationURI(t, base)
	ctx := context.Background()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, name) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(ctx)
	for _, test := range []struct {
		name    string
		missing []string
	}{
		// A Default from before github-cli gets it once, through one candidate.
		{name: "before github-cli", missing: []string{"github-cli"}},
		// A Default from before Claude Code gets both in the same upgrade.
		{name: "before claude", missing: []string{"claude", "github-cli"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := environment.DefaultDefinition()
			old.Tools = slices.DeleteFunc(old.Tools, func(tool environment.ToolChoice) bool { return slices.Contains(test.missing, tool.ID) })
			_, err := store.profileCollection().UpdateOne(ctx, bson.M{"_id": environment.DefaultProfileID}, bson.M{"$set": bson.M{"definition": old, "revision": int64(3), "status": "ready"}})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err = store.bootstrapDefaultEnvironmentProfile(ctx); err != nil {
					t.Fatal(err)
				}
			}
			profile, err := store.EnvironmentProfile(ctx, "owner", environment.DefaultProfileID)
			if err != nil || profile.Revision != 4 || profile.Status != "preparing" || len(profile.Definition.Tools) != 4 || !slices.ContainsFunc(profile.TargetDefinition().Tools, func(tool environment.ToolChoice) bool { return tool.ID == "github-cli" }) {
				t.Fatal(profile, err)
			}
		})
	}
}
