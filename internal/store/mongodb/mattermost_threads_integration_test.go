//go:build integration

package mongodb

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMattermostThreadSnapshotSequenceAndRollback(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	link := mattermost.Link{Instance: "server", ChannelID: "channel", ConversationID: "conversation"}
	if err := store.InsertMattermostLinkAt(ctx, link, 0); err != nil {
		t.Fatal(err)
	}
	load := func() mattermost.OutputCheckpoint {
		t.Helper()
		checkpoint, err := store.MattermostCheckpoint(ctx, link)
		if err != nil {
			t.Fatal(err)
		}
		return checkpoint
	}
	advance := func(previous mattermost.OutputCheckpoint, next uint64, threads *mattermost.OutputThreads, want bool) {
		t.Helper()
		if got, err := store.AdvanceMattermostCheckpoint(ctx, link, previous.Checkpoint, next, threads); err != nil || got != want {
			t.Fatalf("advance from %d to %d = %t, %v, want %t", previous.Seq, next, got, err, want)
		}
	}
	threads := mattermost.OutputThreads{BotID: "bot", OwnerID: "owner",
		Primary: mattermost.OutputThread{RootID: "primary", TurnOpen: true, TurnID: "turn", ExecutionID: "exec", Generation: 2},
		Peer:    mattermost.OutputThread{RootID: "peer"},
	}
	initial := load()
	if initial.Threads != (mattermost.OutputThreads{}) {
		t.Fatalf("legacy link acquired threads: %+v", initial)
	}
	advance(initial, 1, &threads, true)
	advance(initial, 2, &mattermost.OutputThreads{}, false)
	checkpoint := load()
	if checkpoint.Seq != 1 || checkpoint.Threads != threads {
		t.Fatalf("CAS did not save the cursor and both roles together: %+v", checkpoint)
	}

	collection := store.database.Collection(MattermostLinksCollection)
	filter := mattermostLinkFilter(link)
	set := func(fields bson.M) {
		t.Helper()
		if result, err := collection.UpdateOne(ctx, filter, bson.M{"$set": fields}); err != nil || result.MatchedCount != 1 {
			t.Fatalf("update test row: %v", err)
		}
	}
	t.Run("mismatched stamp", func(t *testing.T) {
		set(bson.M{"output_threads.seq": uint64(9)})
		if got := load(); got.Seq != 1 || got.Threads != (mattermost.OutputThreads{}) {
			t.Fatalf("loaded a snapshot from a different sequence: %+v", got)
		}
		set(bson.M{"output_threads.seq": uint64(1)})
	})
	t.Run("old writer advances only the cursor", func(t *testing.T) {
		// This is the previous build's exact-generation update. The extra
		// field remains in BSON after rollback and cannot revive on upgrade.
		advance(checkpoint, 2, nil, true)
		var raw mattermostDeliveryRecord
		if err := collection.FindOne(ctx, filter).Decode(&raw); err != nil || raw.OutputThreads == nil ||
			raw.OutputThreads.Seq != 1 || raw.OutputThreads.Threads != threads {
			t.Fatalf("old writer did not leave the old snapshot in place: %+v, %v", raw, err)
		}
		current := load()
		if current.Seq != 2 || current.Threads != (mattermost.OutputThreads{}) {
			t.Fatalf("upgrade loaded a snapshot from before the rollback: %+v", current)
		}
		cleared := mattermost.OutputThreads{BotID: "bot", OwnerID: "owner"}
		advance(current, 3, &cleared, true)
		if got := load(); got.Seq != 3 || got.Threads != cleared {
			t.Fatalf("new writer did not commit empty roots: %+v", got)
		}
	})

	t.Run("replaced link", func(t *testing.T) {
		old := load()
		if err := store.DeleteMattermostLink(ctx, link, old.Generation); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertMattermostLinkAt(ctx, link, old.Seq); err != nil {
			t.Fatal(err)
		}
		advance(old, old.Seq+1, &threads, false)
		if got := load(); got.Seq != old.Seq || got.Generation == old.Generation || got.Threads != (mattermost.OutputThreads{}) {
			t.Fatalf("stale writer changed the replacement link: %+v", got)
		}
	})
}
