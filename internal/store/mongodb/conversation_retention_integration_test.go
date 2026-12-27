//go:build integration

package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// A link is stored once by key: a repeat returns the first one unchanged,
// a lookup finds it by key, a missing key is not an error.
func TestSubagentLinksAreStoredOnceByKey(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	link := conversation.SubagentLink{ID: "link|c1|peer|codex|t2", Kind: "link", ConversationID: "c1", Role: conversation.Peer, Provider: "codex",
		ChildID: "t2", ParentThreadID: "t1", Via: "spawn", Generation: 1, FirstSeq: 7, CreatedAt: now}
	stored, err := store.InsertSubagentLink(ctx, link)
	if err != nil || stored != link {
		t.Fatalf("insert = %+v %v", stored, err)
	}
	again := link
	again.ParentThreadID, again.Generation, again.FirstSeq = "other", 2, 99
	if stored, err := store.InsertSubagentLink(ctx, again); err != nil || stored != link {
		t.Fatalf("repeat = %+v %v, want the first link", stored, err)
	}
	if found, ok, err := store.SubagentLinkByID(ctx, link.ID); err != nil || !ok || found != link {
		t.Fatalf("lookup = %+v %v %v", found, ok, err)
	}
	if _, ok, err := store.SubagentLinkByID(ctx, "link|c1|peer|codex|missing"); err != nil || ok {
		t.Fatalf("missing lookup = %v %v", ok, err)
	}
	// A retention record of another kind under the key is not a link.
	if _, err := store.database.Collection(ConversationRetentionCollection).InsertOne(ctx, bson.M{"_id": "floor|c1", "kind": "floor", "conversation_id": "c1", "events_through": int64(3)}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.SubagentLinkByID(ctx, "floor|c1"); err != nil || ok {
		t.Fatalf("floor read as a link: %v %v", ok, err)
	}
	if count, err := store.database.Collection(ConversationRetentionCollection).CountDocuments(ctx, bson.M{"kind": "link"}); err != nil || count != 1 {
		t.Fatalf("links stored = %d %v", count, err)
	}
}
