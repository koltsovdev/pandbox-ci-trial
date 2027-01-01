//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestConversationHistoryMongoPagingAndRetention(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 80; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("history", seq, now, "stored")); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"older", "history", "hidden", "other"} {
		pair := conversation.Conversation{ID: id, SessionID: "sandbox", OwnerID: "owner", IdempotencyKey: id,
			Fingerprint: strings.Repeat("f", 64), Status: conversation.StatusActive, EventSeq: 83, Revision: 1,
			Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentReady}},
			CreatedAt:    now.Add(time.Duration(i) * time.Second), UpdatedAt: now, ActivityAt: now}
		switch id {
		case "older":
			pair.Status = conversation.StatusStopped
		case "history":
			pair.LaunchSession = "sandbox"
		case "hidden":
			pair.Status, pair.EventSeq = conversation.StatusFailed, 0
		case "other":
			pair.OwnerID = "other"
		}
		if inserted, err := store.InsertConversation(ctx, pair); err != nil || !inserted {
			t.Fatalf("insert %s: %v %v", id, inserted, err)
		}
	}
	items, err := store.ConversationsOn(ctx, "owner", "sandbox")
	var ids []string
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	if err != nil || !slices.Equal(ids, []string{"history", "older"}) {
		t.Fatalf("saved conversations = %v, %v", ids, err)
	}
	if !items[0].Canonical || items[1].Canonical {
		t.Fatalf("canonical launch projection = %+v", items)
	}
	if _, err := store.HistorySession(ctx, "owner", "other"); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("foreign conversation = %v", err)
	}
	if _, err := store.HistorySession(ctx, "owner", "hidden"); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("refused Create receipt = %v", err)
	}
	assertWindow := func(store *Store, query conversation.HistoryQuery, floor, through uint64, want []uint64) {
		t.Helper()
		window, err := store.ConversationHistoryWindow(ctx, "history", query)
		var seq []uint64
		for _, row := range window.Events {
			if row.Seq > window.Floor {
				seq = append(seq, row.Seq)
			}
		}
		if err != nil || window.Floor != floor || window.PublishedThrough != through || !slices.Equal(seq, want) {
			t.Fatalf("window floor=%d, through=%d, sequences=%v, err=%v", window.Floor, window.PublishedThrough, seq, err)
		}
	}
	assertWindow(store, conversation.HistoryQuery{Limit: 3}, 0, 80, []uint64{80, 79, 78})
	before := uint64(78)
	assertWindow(store, conversation.HistoryQuery{Limit: 3, Before: &before}, 0, 80, []uint64{77, 76, 75})
	for _, query := range []conversation.HistoryQuery{
		{Limit: 3, Before: &before, ContextLimit: 2},
		{Limit: 3, After: new(uint64(74)), ContextLimit: 2},
	} {
		window, err := store.ConversationHistoryWindow(ctx, "history", query)
		var preceding []uint64
		for _, row := range window.Context {
			preceding = append(preceding, row.Seq)
		}
		if err != nil || !slices.Equal(preceding, []uint64{74, 73}) {
			t.Fatalf("context: got %v, %v, want 74,73", preceding, err)
		}
	}

	var removed atomic.Bool
	monitor := &event.CommandMonitor{Started: func(_ context.Context, started *event.CommandStartedEvent) {
		if started.CommandName == "getMore" && started.DatabaseName == store.database.Name() && removed.CompareAndSwap(false, true) {
			if err := store.removeEventPrefix(context.Background(), "history", 77); err != nil {
				t.Error(err)
			}
		}
	}}
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("MONGO_TEST_URI")).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	reader := &Store{client: client, database: client.Database(store.database.Name())}
	after := uint64(0)
	assertWindow(reader, conversation.HistoryQuery{Limit: 40, After: &after}, 77, 80, []uint64{78, 79, 80})
	if !removed.Load() {
		t.Fatal("retention did not run during the Mongo cursor")
	}
	assertWindow(store, conversation.HistoryQuery{Limit: 4, Before: &before}, 77, 80, nil)
}
