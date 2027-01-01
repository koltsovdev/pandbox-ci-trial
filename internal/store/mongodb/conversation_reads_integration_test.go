//go:build integration

package mongodb

import (
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Two devices read at once, in any order: the place is the furthest one and
// never goes back, and only a write that moved it reports so.
func TestReadPlaceOnlyMovesForward(t *testing.T) {
	store := pairMongoStore(t)
	devices := []*Store{storeWith(t, store, "first-device", nil), storeWith(t, store, "second-device", nil)}
	for range 5 {
		if _, err := store.database.Collection(ConversationReadsCollection).DeleteMany(t.Context(), bson.M{}); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		var moves atomic.Int64
		for device, connection := range devices {
			for step := range 10 {
				group.Go(func() {
					through := uint64(2*step + device + 1)
					moved, err := connection.AdvanceRead(t.Context(), "owner", "chat", through)
					if err != nil {
						t.Error(err)
					}
					if moved {
						moves.Add(1)
					}
					if place, err := connection.ReadThrough(t.Context(), "chat"); err != nil || place < through {
						t.Errorf("place %d after reading through %d: %v", place, through, err)
					}
				})
			}
		}
		group.Wait()
		if place, err := store.ReadThrough(t.Context(), "chat"); err != nil || place != 20 || moves.Load() < 1 {
			t.Fatalf("place = %d, %v after %d moves, want 20", place, err, moves.Load())
		}
		for _, through := range []uint64{20, 3} {
			if moved, err := store.AdvanceRead(t.Context(), "owner", "chat", through); err != nil || moved {
				t.Fatalf("reading through %d again: moved %t, %v", through, moved, err)
			}
		}
	}
}

// The whole path on MongoDB: a closed conversation is read to its end, the
// count follows, and its record, the activity time included, is not written.
func TestMarkReadOnMongo(t *testing.T) {
	u := newUnreadStand(t)
	seedProviderSandbox(t, u.store, "chat", u.from)
	u.chat("chat", "chat", func(c *conversation.Conversation) { c.EventSeq = 9 }) // five of them wait in the outbox
	u.journal("chat", repeated(4, said("text"))...)
	stored := func() (raw bson.Raw) {
		t.Helper()
		if err := u.store.database.Collection(ConversationsCollection).FindOne(t.Context(), bson.M{"_id": "chat"}).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before, activity := stored(), u.list("chat")["chat"].ActivityAt
	service := conversation.NewService(u.store, nil, nil, slog.New(slog.DiscardHandler))
	var signals atomic.Int64
	service.SetReadNotifier(func(owner, sandbox string) {
		if owner != "owner" || sandbox != "chat" {
			t.Errorf("signal for %s/%s", owner, sandbox)
		}
		signals.Add(1)
	})
	for _, step := range []struct {
		owner, id string
		through   uint64
		err       error
		unread    int
		signals   int64
	}{
		{"owner", "chat", 3, nil, 1, 1},
		{"owner", "chat", 2, nil, 1, 1},
		{"owner", "chat", 5, conversation.ErrReadPosition, 1, 1},
		{"other", "chat", 4, conversation.ErrNotFound, 1, 1},
		{"owner", "absent", 4, conversation.ErrNotFound, 1, 1},
		{"owner", "chat", 4, nil, 0, 2},
	} {
		if err := service.MarkRead(t.Context(), step.owner, step.id, step.through); !errors.Is(err, step.err) {
			t.Fatalf("%+v: %v", step, err)
		}
		u.want("after a read", "chat", step.unread, uint64(4*step.unread)) // the fourth is the last
		if signals.Load() != step.signals {
			t.Fatalf("%+v: %d signals", step, signals.Load())
		}
	}
	if after := stored(); string(after) != string(before) || !u.list("chat")["chat"].ActivityAt.Equal(activity) {
		t.Fatalf("reading wrote the conversation:\n%s\n%s", before, after)
	}
}
