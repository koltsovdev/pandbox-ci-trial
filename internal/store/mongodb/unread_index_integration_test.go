//go:build integration

package mongodb

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var quickUnreadBuild = IndexBuild{Attempt: time.Minute, Pause: 5 * time.Millisecond, MaxPause: 20 * time.Millisecond}

// Until its index is ready the list has no count, which is not a failure,
// and read places are saved. The feed's readiness is its own.
func TestUnreadIndexIsBuiltApartFromTheSchema(t *testing.T) {
	store := pairMongoStore(t)
	from := time.Now().UTC().Truncate(time.Millisecond)
	u := &unreadStand{t: t, store: store, from: from}
	if err := store.StartUnreadCounting(t.Context(), from); err != nil {
		t.Fatal(err)
	}
	seedProviderSandbox(t, store, "chat", from)
	u.chat("chat", "chat", nil)
	u.journal("chat", repeated(3, said("text"))...)
	u.want("before the index", "chat", 0, 0)
	if moved, err := store.AdvanceRead(t.Context(), "owner", "chat", 1); err != nil || !moved {
		t.Fatalf("read place before the index: %t, %v", moved, err)
	}
	if feedIndexNames(t, store)[unreadIndexName] != nil {
		t.Fatal("the schema creates the unread index")
	}
	for range 2 { // a later start confirms the built index the same way
		started := &Store{client: store.client, database: store.database}
		if err := started.StartUnreadCounting(t.Context(), from.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var states []string
		ready := 0
		started.KeepUnreadIndex(t.Context(), slog.New(recordStates{&states}), quickUnreadBuild, func() { ready++ })
		if ready != 1 || !slices.Equal(states, []string{"ready"}) || started.FeedReady() {
			t.Fatalf("ready called %d times, logged %v, feed ready %t", ready, states, started.FeedReady())
		}
		(&unreadStand{t: t, store: started, from: from}).want("with the index", "chat", 2, 2)
	}
}

// A failing build leaves one line for its reason, is tried again and
// succeeds once the cause is gone: here a view, which can have no index, is
// in the place of the events.
func TestUnreadIndexBuildIsRetried(t *testing.T) {
	store := pairMongoStore(t)
	if err := store.StartUnreadCounting(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	events := store.database.Collection(ConversationEventsCollection)
	if err := events.Drop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.database.CreateView(t.Context(), ConversationEventsCollection, ConversationsCollection, bson.A{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	states := make(chan string, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.KeepUnreadIndex(ctx, slog.New(sendStates{states}), quickUnreadBuild, func() { states <- "called" })
	}()
	if first := <-states; first != "failed" || store.unreadReady.Load() {
		t.Fatalf("an index on a view: %s, ready %t", first, store.unreadReady.Load())
	}
	time.Sleep(10 * quickUnreadBuild.MaxPause) // several more failures of the same reason
	if err := events.Drop(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-done
	if next, last := <-states, <-states; next != "ready" || last != "called" || len(states) != 0 || !store.unreadReady.Load() {
		t.Fatalf("after the cause is gone: %s, %s, %d more", next, last, len(states))
	}
}

// An index built for another start date, or another index of the same name,
// is not dropped and not tried again: one line, and a list without counts.
func TestUnreadIndexOfAnotherDateIsReportedOnce(t *testing.T) {
	built := newUnreadStand(t)
	seedProviderSandbox(t, built.store, "chat", built.from)
	built.chat("chat", "chat", nil)
	built.journal("chat", said("text"))
	built.want("with its own index", "chat", 1, 1)
	if _, err := built.store.database.Collection(InstallationsCollection).UpdateOne(t.Context(), bson.M{"_id": "installation"},
		bson.M{"$set": bson.M{"unread_from": built.from.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	started := &Store{client: built.store.client, database: built.store.database}
	if err := started.StartUnreadCounting(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	var states []string
	started.KeepUnreadIndex(t.Context(), slog.New(recordStates{&states}), quickUnreadBuild, func() { t.Error("announced with the index of another date") })
	if !slices.Equal(states, []string{"conflict"}) || started.unreadReady.Load() || feedIndexNames(t, started)[unreadIndexName] == nil {
		t.Fatalf("logged %v, ready %t", states, started.unreadReady.Load())
	}
	(&unreadStand{t: t, store: started, from: built.from}).want("without a usable index", "chat", 0, 0)
}

// sendStates sends the state of each log line.
type sendStates struct{ states chan string }

func (sendStates) Enabled(context.Context, slog.Level) bool { return true }
func (s sendStates) Handle(_ context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "state" {
			s.states <- attr.Value.String()
		}
		return true
	})
	return nil
}
func (s sendStates) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s sendStates) WithGroup(string) slog.Handler      { return s }

// The date of the first start stays through later starts and through an
// older version, which knows nothing of it.
func TestTheFirstStartOfUnreadCountsIsKept(t *testing.T) {
	store := pairMongoStore(t)
	first := time.Now().UTC().Truncate(time.Millisecond)
	for _, now := range []time.Time{first, first.Add(time.Hour), first.Add(-time.Hour)} {
		if err := store.StartUnreadCounting(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if got := store.unreadFrom.Load(); !got.Equal(first) {
			t.Fatalf("a start at %s counts from %s, want %s", now, got, first)
		}
		// What any version does at its start.
		if _, err := store.InstallationID(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := store.Initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	missing, _ := providerMongoStore(t)
	if err := missing.StartUnreadCounting(t.Context(), first); err == nil {
		t.Fatal("a start without the installation record saved nothing and did not fail")
	}
}
