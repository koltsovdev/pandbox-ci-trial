//go:build integration

package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Merges can be confirmed in another order than the owner decided. Each
// owner and repository keeps the choice that was decided last.
func TestBranchChoicesKeepTheLatestDecision(t *testing.T) {
	store, ctx := mongoStoreWithCollections(t, BranchChoicesCollection)
	store.mutationCtx = ctx
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		owner, host, project string
		remove               bool
		after                time.Duration
	}{
		{"owner", "", "team/api", true, time.Minute},
		{"owner", "", "team/api", false, 0}, // decided earlier, confirmed later
		{"owner", "", "team/api", false, time.Minute},
		{"owner", "github", "team/api", false, 0},
		{"owner", "github", "team/api", true, time.Millisecond},
		{"owner", "", "team/web", true, 0},
		{"owner", "", "team/web", false, time.Hour},
		{"other", "", "team/api", false, time.Hour},
	} {
		if err := store.RememberBranchChoice(ctx, conversation.BranchChoice{OwnerID: step.owner, Host: step.host, Project: step.project,
			DeleteBranch: step.remove, DecidedAt: at.Add(step.after)}); err != nil {
			t.Fatalf("%+v: %v", step, err)
		}
	}
	choices, err := store.BranchChoices(ctx, "owner")
	if err != nil || len(choices) != 3 {
		t.Fatalf("choices = %+v, %v", choices, err)
	}
	want := map[string]conversation.BranchChoice{
		"/team/api":       {OwnerID: "owner", Project: "team/api", DeleteBranch: true, DecidedAt: at.Add(time.Minute)},
		"github/team/api": {OwnerID: "owner", Host: "github", Project: "team/api", DeleteBranch: true, DecidedAt: at.Add(time.Millisecond)},
		"/team/web":       {OwnerID: "owner", Project: "team/web", DecidedAt: at.Add(time.Hour)},
	}
	for _, got := range choices {
		if got != want[got.Host+"/"+got.Project] {
			t.Errorf("choice = %+v", got)
		}
	}
	if n, err := store.database.Collection(BranchChoicesCollection).CountDocuments(ctx, bson.M{}); err != nil || n != 4 {
		t.Fatalf("documents = %d, %v", n, err)
	}
}
