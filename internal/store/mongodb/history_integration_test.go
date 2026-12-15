//go:build integration

package mongodb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func historyMongoStore(t *testing.T) *Store {
	t.Helper()
	names := slices.Concat(historyCollections, []string{InstallationsCollection, ManagerLocksCollection})
	store, ctx := mongoStoreWithCollections(t, names...)
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

func storedEvent(id string, seq uint64, at time.Time, text string) conversation.Event {
	return conversation.Event{ConversationID: id, Seq: seq, Type: conversation.EventAgentText, Role: conversation.Primary, Agent: "claude", At: at,
		Data: map[string]any{"text": text}, Full: true}
}

// The floor: events at or below it are refused as removed, reads start
// above it, the end counts it, and a late write below it is never served
// and goes with the next removal round. Memory never keeps a floor below
// the durable one past a raise whose answer was lost or a finished
// deletion.
func TestEventFloorRefusesAndHides(t *testing.T) {
	t.Run("a raise applied with its answer lost", lostRaiseAnswer)
	t.Run("a deletion finished from a floor memory did not know", finishedFloorIsRemembered)
	t.Run("a late write of a conversation with nothing more to remove", lateWriteGoesWithTheNextRound)
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 4; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.removeEventPrefix(ctx, "c1", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertConversationEvent(ctx, storedEvent("c1", 2, now, "again")); !errors.Is(err, conversation.ErrEventEvicted) {
		t.Fatalf("insert below the floor = %v, want ErrEventEvicted", err)
	}
	events, err := store.ConversationEventsAfter(ctx, "c1", 0, 10)
	if err != nil || len(events) != 2 || events[0].Seq != 3 {
		t.Fatalf("events = %+v %v", events, err)
	}
	// A reader without the conversation's stripe remembers nothing: a raise
	// may run meanwhile.
	reader := &Store{client: store.client, database: store.database}
	if events, err := reader.ConversationEventsAfter(ctx, "c1", 0, 10); err != nil || len(events) != 2 {
		t.Fatalf("events = %+v %v", events, err)
	}
	if _, cached := reader.floors.cached("c1"); cached {
		t.Fatal("a read without the stripe remembered the floor")
	}
	// A Manager that never read the floor (a new process) sees it too.
	fresh := &Store{client: store.client, database: store.database}
	if err := fresh.InsertConversationEvent(ctx, storedEvent("c1", 1, now, "again")); !errors.Is(err, conversation.ErrEventEvicted) {
		t.Fatalf("a fresh store's insert below the floor = %v", err)
	}
	if end, err := fresh.ConversationEventsEnd(ctx, "c1"); err != nil || end != 4 {
		t.Fatalf("end = %d %v", end, err)
	}
	if err := fresh.removeEventPrefix(ctx, "c1", 4); err != nil {
		t.Fatal(err)
	}
	if end, err := fresh.ConversationEventsEnd(ctx, "c1"); err != nil || end != 4 {
		t.Fatalf("end after removing all = %d %v", end, err)
	}
	// A late write of an earlier Manager below the floor.
	late := conversationEventDocument{ID: eventDocumentID("c1", 3), Event: storedEvent("c1", 3, now, "late")}
	if _, err := store.database.Collection(ConversationEventsCollection).InsertOne(ctx, late); err != nil {
		t.Fatal(err)
	}
	if events, err := fresh.ConversationEventsAfter(ctx, "c1", 0, 10); err != nil || len(events) != 0 {
		t.Fatalf("a late write below the floor is served: %+v %v", events, err)
	}
	// The next removal of the conversation's prefix deletes it.
	for seq := uint64(5); seq <= 6; seq++ {
		if err := fresh.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	if err := fresh.removeEventPrefix(ctx, "c1", 5); err != nil {
		t.Fatal(err)
	}
	if count, err := store.database.Collection(ConversationEventsCollection).CountDocuments(ctx, bson.M{"conversation_id": "c1"}); err != nil || count != 1 {
		t.Fatalf("after the next removal %d events, %v", count, err)
	}
	// A removal interrupted after its floor (an earlier Manager stopped) is
	// finished by the first pass of the next keeper.
	if err := fresh.raiseEventFloor(ctx, "c1", 6); err != nil {
		t.Fatal(err)
	}
	keeper := NewHistoryKeeper(&Store{client: store.client, database: store.database}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	keeper.pass(ctx)
	if count, err := store.database.Collection(ConversationEventsCollection).CountDocuments(ctx, bson.M{"conversation_id": "c1"}); err != nil || count != 0 {
		t.Fatalf("after the keeper's first pass %d events, %v", count, err)
	}
}

// A read is bounded by bytes and never empty while events are left: the
// largest allowed event comes alone. What it fetches is bounded too.
func TestEventReadsAreBoundedByBytes(t *testing.T) {
	t.Run("what a page fetches", pagePrefetchIsBounded)
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	sizes := []int{1 << 20, 2 << 20, 10 << 20, 100}
	for index, size := range sizes {
		if err := store.InsertConversationEvent(ctx, storedEvent("c1", uint64(index+1), now, strings.Repeat("x", size))); err != nil {
			t.Fatal(err)
		}
	}
	var pages [][]uint64
	after := uint64(0)
	for range 10 {
		events, err := store.ConversationEventsAfter(ctx, "c1", after, 200)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) == 0 {
			break
		}
		var page []uint64
		for _, e := range events {
			page = append(page, e.Seq)
		}
		pages, after = append(pages, page), events[len(events)-1].Seq
	}
	want := [][]uint64{{1, 2}, {3}, {4}}
	if len(pages) != len(want) {
		t.Fatalf("pages = %v, want %v", pages, want)
	}
	for index := range want {
		if len(pages[index]) != len(want[index]) || pages[index][0] != want[index][0] {
			t.Fatalf("pages = %v, want %v", pages, want)
		}
	}
}

// historyBase stores two conversations: an open one with old events, and a
// settled one, ended between them, with its message set; events of an
// unrelated later time come after.
func historyBase(t *testing.T, store *Store, base time.Time) {
	t.Helper()
	ctx := t.Context()
	text := strings.Repeat("h", 100<<10)
	for seq := uint64(1); seq <= 10; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("open", seq, base.Add(time.Duration(seq)*time.Minute), text)); err != nil {
			t.Fatal(err)
		}
	}
	stopped := base.Add(5*time.Minute + 30*time.Second)
	ended := conversation.Conversation{ID: "ended", OwnerID: "owner", IdempotencyKey: "ended", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox",
		Status: conversation.StatusStopped, Revision: 3, CreatedAt: base, UpdatedAt: stopped, ActivityAt: stopped, StoppedAt: &stopped,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}}}}
	open := ended
	open.ID, open.IdempotencyKey, open.Status, open.StoppedAt = "open", "open", conversation.StatusActive, nil
	open.SessionID = "sandbox-open"
	for _, c := range []conversation.Conversation{ended, open} {
		if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
			t.Fatalf("insert %s = %v %v", c.ID, inserted, err)
		}
	}
	for _, id := range []string{"ended", "open"} {
		payload := conversation.MessagePayload{ConversationID: id, MessageID: "m1", Ref: "r1", To: conversation.Primary, Delivery: conversation.DeliverySteer,
			Text: text, IdempotencyKey: "k-" + id, Fingerprint: strings.Repeat("a", 64), CreatedAt: base}
		if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
			t.Fatalf("payload %s = %v %v", id, inserted, err)
		}
	}
}

// directUse is the use summed straight from the documents.
func directUse(t *testing.T, store *Store) int64 {
	t.Helper()
	total := int64(0)
	for _, name := range historyCollections {
		size, err := store.sumSizes(t.Context(), name, bson.M{})
		if err != nil {
			t.Fatal(err)
		}
		total += size
	}
	return total
}

// Over the limit the oldest history goes first, across conversations and
// inside an open one: events by time, a settled conversation's whole
// message set at its end; the open conversation's messages and every state
// stay; the estimate equals what is stored, collection by collection and
// category by category. Within the limit the keeper does not estimate again
// at every check.
func TestKeeperRemovesTheOldestHistoryFirst(t *testing.T) {
	t.Run("the breakdown of the estimate", breakdownMatchesTheDocuments)
	t.Run("conversations interleaved in time", interleavedConversationsCountOnce)
	t.Run("within the limit while the quick use is above it", withinLimitWaitsForGrowth)
	store := historyMongoStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	historyBase(t, store, base)
	keeper := NewHistoryKeeper(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	keeper.hysteresisMin, keeper.roundMin = 0, 1
	estimate, err := keeper.estimateUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if direct := directUse(t, store); estimate.UsedBytes != direct {
		t.Fatalf("estimate %d, stored %d", estimate.UsedBytes, direct)
	}
	categories := int64(0)
	for _, category := range estimate.Categories {
		categories += category.UsedBytes
	}
	if categories != estimate.UsedBytes {
		t.Fatalf("categories sum to %d of %d", categories, estimate.UsedBytes)
	}
	// A limit that holds about six of the ten old events and the rest.
	limit := estimate.UsedBytes - 650<<10
	if _, err := store.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation"},
		bson.M{"$set": bson.M{historyPolicyField: HistoryPolicy{Revision: 1, LimitBytes: limit}}}); err != nil {
		t.Fatal(err)
	}
	keeper.pass(ctx)
	if usage := keeper.Usage(); usage.State != "complete" || usage.Estimate.UsedBytes > limit {
		t.Fatalf("after the pass: %+v", usage)
	}
	events, err := store.ConversationEventsAfter(ctx, "open", 0, 100)
	if err != nil || len(events) == 0 {
		t.Fatalf("events = %v %v", len(events), err)
	}
	removedThrough := events[0].Seq - 1
	if removedThrough < 5 {
		t.Fatalf("removed through %d: the set that ended after event 5 went first", removedThrough)
	}
	var ended conversation.Conversation
	if err := store.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"_id": "ended"}).Decode(&ended); err != nil || ended.MessagesRemovedAt == nil || ended.Revision != 4 {
		t.Fatalf("ended conversation = removed %v revision %d, %v", ended.MessagesRemovedAt, ended.Revision, err)
	}
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx, bson.M{"conversation_id": "ended"}); err != nil || count != 0 {
		t.Fatalf("ended messages left: %d %v", count, err)
	}
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx, bson.M{"conversation_id": "open"}); err != nil || count != 1 {
		t.Fatalf("the open conversation's messages: %d %v", count, err)
	}
	if count, err := store.database.Collection(ConversationsCollection).CountDocuments(ctx, bson.M{}); err != nil || count != 2 {
		t.Fatalf("states: %d %v", count, err)
	}
	if direct := directUse(t, store); direct > limit {
		t.Fatalf("stored %d above the limit %d", direct, limit)
	}
	// A lowered limit removes more of the oldest.
	lower := directUse(t, store) - 300<<10
	if _, err := store.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation"},
		bson.M{"$set": bson.M{historyPolicyField: HistoryPolicy{Revision: 2, LimitBytes: lower}}}); err != nil {
		t.Fatal(err)
	}
	keeper.LimitChanged()
	keeper.pass(ctx)
	after, err := store.ConversationEventsAfter(ctx, "open", 0, 100)
	if err != nil || len(after) == 0 || after[0].Seq <= events[0].Seq {
		t.Fatalf("after lowering: %d events from %v, %v", len(after), after, err)
	}
	if direct := directUse(t, store); direct > lower {
		t.Fatalf("stored %d above the lowered limit %d", direct, lower)
	}
}

// A settled conversation found changed since (its revision moved) is not
// marked; one that is not settled is never a unit.
func TestMessageSetIsRemovedOnlyFromTheSettledRevision(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	historyBase(t, store, time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond))
	if err := store.removeMessageSet(ctx, "ended", 2, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx, bson.M{"conversation_id": "ended"}); err != nil || count != 1 {
		t.Fatalf("a stale revision removed the set: %d %v", count, err)
	}
	units, err := store.oldestUnits(ctx, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range units {
		if unit.messages && unit.conversationID == "open" {
			t.Fatal("the open conversation's messages are a unit")
		}
	}
}

// A prefix removed while a reader's cursor is open (its floor not known to
// the reader) never ends the reader's history early: the removal lands
// between the first batch and the next one of the same cursor, and the
// retained tail is served.
func TestRemovedPrefixNeverHidesTheTail(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 300; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	var armed atomic.Bool
	var opened, continued atomic.Int64
	remover := &Store{client: store.client, database: store.database}
	monitor := &event.CommandMonitor{Started: func(_ context.Context, started *event.CommandStartedEvent) {
		if started.CommandName == "getMore" && started.DatabaseName == store.database.Name() && armed.CompareAndSwap(true, false) {
			continued.Store(started.Command.Lookup("getMore").Int64())
			// Another Manager's keeper removes the first 150 events now.
			if err := remover.removeEventPrefix(context.Background(), "c1", 150); err != nil {
				t.Error(err)
			}
		}
	}, Succeeded: func(_ context.Context, succeeded *event.CommandSucceededEvent) {
		if ns, _ := succeeded.Reply.Lookup("cursor", "ns").StringValueOK(); succeeded.CommandName == "find" && strings.HasSuffix(ns, "."+ConversationEventsCollection) {
			opened.Store(succeeded.Reply.Lookup("cursor", "id").Int64())
		}
	}}
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("MONGO_TEST_URI")).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	reader := &Store{client: client, database: client.Database(store.database.Name())}
	if _, err := reader.eventFloor(ctx, "c1", true); err != nil { // the floor it knows: none
		t.Fatal(err)
	}
	armed.Store(true)
	events, err := reader.ConversationEventsAfter(ctx, "c1", 0, 100)
	if armed.Load() {
		t.Fatal("the removal never ran")
	}
	if opened.Load() == 0 || continued.Load() != opened.Load() {
		t.Fatalf("the removal ran at cursor %d, the read opened %d", continued.Load(), opened.Load())
	}
	// The first batch was read before the removal; the same cursor goes on
	// at the retained tail.
	if err != nil || len(events) != 100 || events[firstEventBatch-1].Seq != firstEventBatch || events[firstEventBatch].Seq != 151 || events[99].Seq != 250-firstEventBatch {
		t.Fatalf("after a prefix removed during the read: %d events, %v", len(events), err)
	}
}

// The end of a conversation's events counts a removal of its whole prefix
// that runs between reading the last event and the floor.
func TestEventsEndCountsAPrefixRemovedDuringTheRead(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	var armed atomic.Bool
	remover := &Store{client: store.client, database: store.database}
	monitor := &event.CommandMonitor{Started: func(_ context.Context, started *event.CommandStartedEvent) {
		if started.CommandName == "find" && started.DatabaseName == store.database.Name() &&
			strings.Contains(started.Command.String(), ConversationEventsCollection) && armed.CompareAndSwap(true, false) {
			if err := remover.removeEventPrefix(context.Background(), "c1", 3); err != nil {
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
	armed.Store(true)
	end, err := reader.ConversationEventsEnd(ctx, "c1")
	if armed.Load() {
		t.Fatal("the removal never ran")
	}
	if err != nil || end != 3 {
		t.Fatalf("end after the whole prefix was removed during the read = %d, %v; want 3", end, err)
	}
}

// A pass that fails is retried by the keeper itself, after a delay, and
// the retry first finishes what was left marked, and only that.
func TestKeeperRetriesAFailedPass(t *testing.T) {
	t.Run("completed message sets", finishedSetsCostNothing)
	store := historyMongoStore(t)
	ctx := t.Context()
	installations := store.database.Collection(InstallationsCollection)
	if err := store.database.RunCommand(ctx, bson.D{{Key: "collMod", Value: InstallationsCollection}, {Key: "validationLevel", Value: "off"}}).Err(); err != nil {
		t.Fatal(err)
	}
	// An unreadable limit fails the pass.
	if _, err := installations.UpdateOne(ctx, bson.M{"_id": "installation"}, bson.M{"$set": bson.M{historyPolicyField: "unreadable"}}); err != nil {
		t.Fatal(err)
	}
	keeper := NewHistoryKeeper(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	keeper.checkEvery, keeper.retryMin, keeper.retryMax = 10*time.Millisecond, 50*time.Millisecond, 400*time.Millisecond
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { keeper.Run(runCtx); close(done) }()
	defer func() { cancel(); <-done }()
	// Read the keeper's state without Usage, which asks for a pass itself.
	state := func() (failed, complete bool) {
		keeper.mu.Lock()
		defer keeper.mu.Unlock()
		return keeper.failed, keeper.estimate != nil
	}
	// Each failed attempt doubles the delay once, up to the bound.
	delay := func() time.Duration {
		keeper.mu.Lock()
		defer keeper.mu.Unlock()
		return keeper.retryDelay
	}
	// Stored events keep asking for passes meanwhile: they wait for the retry.
	asking, asked := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(asked)
		for {
			select {
			case <-asking:
				return
			case <-time.After(2 * time.Millisecond):
				keeper.RequestRetention(false)
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	var delays []time.Duration
	var first time.Time
	for len(delays) < 4 {
		if time.Now().After(deadline) {
			t.Fatalf("retry delays %v", delays)
		}
		if d := delay(); d != 0 && (len(delays) == 0 || delays[len(delays)-1] != d) {
			if len(delays) == 0 {
				first = time.Now()
			}
			delays = append(delays, d)
		}
		time.Sleep(time.Millisecond)
	}
	close(asking)
	<-asked
	if paced := time.Since(first); paced < 300*time.Millisecond {
		t.Fatalf("three retries after %v, want them paced by 50+100+200 ms", paced)
	}
	if want := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}; !slices.Equal(delays, want) {
		t.Fatalf("retry delays %v, want %v", delays, want)
	}
	if failed, _ := state(); !failed {
		t.Fatal("the pass did not fail")
	}
	// Meanwhile a removal stopped after its floor; the limit is readable again.
	if err := store.InsertConversationEvent(ctx, storedEvent("c1", 1, time.Now().UTC(), "e")); err != nil {
		t.Fatal(err)
	}
	if err := store.raiseEventFloor(ctx, "c1", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := installations.UpdateOne(ctx, bson.M{"_id": "installation"}, bson.M{"$unset": bson.M{historyPolicyField: ""}}); err != nil {
		t.Fatal(err)
	}
	for failed, complete := state(); failed || !complete; failed, complete = state() {
		if time.Now().After(deadline) {
			t.Fatal("the failed pass was not retried")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if count, err := store.database.Collection(ConversationEventsCollection).CountDocuments(ctx, bson.M{"conversation_id": "c1"}); err != nil || count != 0 {
		t.Fatalf("the retry left the marked removal: %d %v", count, err)
	}
}

// The limit is saved only within its bounds and only from the revision the
// caller read: the first save from none stored, each later one from the
// one before; a stale revision changes nothing.
func TestHistoryPolicyIsSavedOnlyFromTheExpectedRevision(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	policy, err := store.HistoryPolicy(ctx)
	if err != nil || policy.Revision != 0 || policy.LimitBytes != DefaultHistoryLimit {
		t.Fatalf("default policy = %+v, %v", policy, err)
	}
	for _, limit := range []int64{MinHistoryLimit - 1, MaxHistoryLimit + 1} {
		if _, err := store.UpdateHistoryPolicy(ctx, 0, limit); !errors.Is(err, ErrHistoryLimitInvalid) {
			t.Fatalf("limit %d: %v, want invalid", limit, err)
		}
	}
	if _, err := store.UpdateHistoryPolicy(ctx, 1, MinHistoryLimit); !errors.Is(err, ErrHistoryPolicyChanged) {
		t.Fatalf("a save from an unsaved revision: %v, want changed", err)
	}
	first, err := store.UpdateHistoryPolicy(ctx, 0, MinHistoryLimit)
	if err != nil || first.Revision != 1 || first.LimitBytes != MinHistoryLimit {
		t.Fatalf("first save = %+v, %v", first, err)
	}
	if _, err := store.UpdateHistoryPolicy(ctx, 0, MaxHistoryLimit); !errors.Is(err, ErrHistoryPolicyChanged) {
		t.Fatalf("a second first save: %v, want changed", err)
	}
	second, err := store.UpdateHistoryPolicy(ctx, 1, MaxHistoryLimit)
	if err != nil || second.Revision != 2 || second.LimitBytes != MaxHistoryLimit {
		t.Fatalf("second save = %+v, %v", second, err)
	}
	if _, err := store.UpdateHistoryPolicy(ctx, 1, DefaultHistoryLimit); !errors.Is(err, ErrHistoryPolicyChanged) {
		t.Fatalf("a stale save: %v, want changed", err)
	}
	stored, err := store.HistoryPolicy(ctx)
	if err != nil || stored.Revision != 2 || stored.LimitBytes != MaxHistoryLimit {
		t.Fatalf("stored policy = %+v, %v", stored, err)
	}
}
