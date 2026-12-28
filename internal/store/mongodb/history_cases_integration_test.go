//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The cases below run inside the history tests CI selects by name; they
// are not top-level tests of their own.

func quietKeeper(store *Store) *HistoryKeeper {
	return NewHistoryKeeper(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// storeWith connects another client to store's database, with a command
// monitor and an application name a fail point can select.
func storeWith(t *testing.T, store *Store, appName string, monitor *event.CommandMonitor) *Store {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("MONGO_TEST_URI")).SetAppName(appName).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return &Store{client: client, database: client.Database(store.database.Name())}
}

func setLimit(t *testing.T, store *Store, revision, limit int64) {
	t.Helper()
	if _, err := store.database.Collection(InstallationsCollection).UpdateOne(t.Context(), bson.M{"_id": "installation"},
		bson.M{"$set": bson.M{historyPolicyField: HistoryPolicy{Revision: revision, LimitBytes: limit}}}); err != nil {
		t.Fatal(err)
	}
}

func eventCount(t *testing.T, store *Store, filter bson.M) int64 {
	t.Helper()
	count, err := store.database.Collection(ConversationEventsCollection).CountDocuments(t.Context(), filter)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func firstSeq(t *testing.T, store *Store, conversationID string) uint64 {
	t.Helper()
	events, err := store.ConversationEventsAfter(t.Context(), conversationID, 0, 10)
	if err != nil || len(events) == 0 {
		t.Fatalf("events of %s = %v, %v", conversationID, events, err)
	}
	return events[0].Seq
}

// lostRaiseAnswer: a raise of the floor is applied while its answer is lost
// (a write concern error after the write) and a lower floor is in memory.
// Neither a read nor an insert through that Store may use the old floor,
// before the keeper finishes the deletion and after it. Needs the fail
// point failCommand: CI's MongoDB runs with enableTestCommands=1.
func lostRaiseAnswer(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	const app = "history-lost-raise"
	lost := storeWith(t, store, app, nil)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 6; seq++ {
		if err := lost.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	if err := lost.removeEventPrefix(ctx, "c1", 2); err != nil {
		t.Fatal(err)
	}
	if floor, cached := lost.floors.cached("c1"); !cached || floor != 2 {
		t.Fatalf("the floor in memory = %d %v, want 2", floor, cached)
	}
	admin := store.client.Database("admin")
	if err := admin.RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}},
		{Key: "data", Value: bson.M{"failCommands": bson.A{"findAndModify"}, "appName": app,
			"writeConcernError": bson.M{"code": 64, "errmsg": "the answer of the raise is lost"}}}}).Err(); err != nil {
		t.Fatalf("configureFailPoint (needs enableTestCommands=1): %v", err)
	}
	t.Cleanup(func() {
		_ = admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	if err := lost.raiseEventFloor(ctx, "c1", 4); err == nil {
		t.Fatal("the raise answered without the lost answer")
	}
	var durable floorDocument
	if err := store.database.Collection(ConversationRetentionCollection).FindOne(ctx, bson.M{"_id": floorID("c1")}).Decode(&durable); err != nil || durable.EventsThrough != 4 {
		t.Fatalf("the durable floor = %d, %v; want 4 (the raise applied)", durable.EventsThrough, err)
	}
	// Events 3 and 4 are still stored, below the real floor.
	if seq := firstSeq(t, lost, "c1"); seq != 5 {
		t.Fatalf("after the lost answer a read starts at %d, want 5", seq)
	}
	if err := lost.InsertConversationEvent(ctx, storedEvent("c1", 3, now, "e")); !errors.Is(err, conversation.ErrEventEvicted) {
		t.Fatalf("an insert below the real floor = %v, want ErrEventEvicted", err)
	}
	// The failed round leaves the deletion to the keeper's next pass.
	if err := quietKeeper(lost).finishMarked(ctx); err != nil {
		t.Fatal(err)
	}
	if left := eventCount(t, store, bson.M{"conversation_id": "c1", "seq": bson.M{"$lte": 4}}); left != 0 {
		t.Fatalf("%d events left below the floor", left)
	}
	if err := lost.InsertConversationEvent(ctx, storedEvent("c1", 3, now, "again")); !errors.Is(err, conversation.ErrEventEvicted) {
		t.Fatalf("an insert of a deleted sequence = %v, want ErrEventEvicted", err)
	}
	if seq := firstSeq(t, lost, "c1"); seq != 5 {
		t.Fatalf("after the deletion a read starts at %d, want 5", seq)
	}
}

// finishedFloorIsRemembered: memory holds a lower floor than the durable
// one (a raise this process did not see answered, applied later) when the
// keeper finishes that floor's deletion. The deleted sequences are refused,
// not stored again.
func finishedFloorIsRemembered(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	own := &Store{client: store.client, database: store.database}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := uint64(1); seq <= 6; seq++ {
		if err := own.InsertConversationEvent(ctx, storedEvent("c1", seq, now, "e")); err != nil {
			t.Fatal(err)
		}
	}
	if err := own.removeEventPrefix(ctx, "c1", 2); err != nil {
		t.Fatal(err)
	}
	late := &Store{client: store.client, database: store.database}
	if err := late.raiseEventFloor(ctx, "c1", 4); err != nil {
		t.Fatal(err)
	}
	if err := quietKeeper(own).finishMarked(ctx); err != nil {
		t.Fatal(err)
	}
	if err := own.InsertConversationEvent(ctx, storedEvent("c1", 3, now, "again")); !errors.Is(err, conversation.ErrEventEvicted) {
		t.Fatalf("an insert of a sequence the keeper deleted = %v, want ErrEventEvicted", err)
	}
	if seq := firstSeq(t, own, "c1"); seq != 5 {
		t.Fatalf("a read starts at %d, want 5", seq)
	}
}

// lateWriteGoesWithTheNextRound: a late write below the floor of a
// conversation that has nothing more to remove is deleted by the next
// removal round, as the oldest event, before newer history.
func lateWriteGoesWithTheNextRound(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	text := strings.Repeat("h", 100<<10)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("stopped", seq, base.Add(time.Duration(seq)*time.Minute), text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.removeEventPrefix(ctx, "stopped", 3); err != nil {
		t.Fatal(err)
	}
	late := conversationEventDocument{ID: eventDocumentID("stopped", 2), Event: storedEvent("stopped", 2, base.Add(2*time.Minute), text)}
	if _, err := store.database.Collection(ConversationEventsCollection).InsertOne(ctx, late); err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 10; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("open", seq, base.Add(time.Duration(10+seq)*time.Minute), text)); err != nil {
			t.Fatal(err)
		}
	}
	// Just above the limit: the round removes about 5 % of it, less than
	// one event.
	setLimit(t, store, 1, directUse(t, store)-1<<10)
	keeper := quietKeeper(store)
	keeper.hysteresisMin, keeper.roundMin = 0, 1
	keeper.pass(ctx)
	if left := eventCount(t, store, bson.M{"conversation_id": "stopped"}); left != 0 {
		t.Fatalf("the late write below the floor is left: %d events", left)
	}
	if kept := eventCount(t, store, bson.M{"conversation_id": "open"}); kept != 10 {
		t.Fatalf("newer history went instead: %d of 10 events kept", kept)
	}
	if usage := keeper.Usage(); usage.State != usageComplete || usage.Estimate.UsedBytes != directUse(t, store) {
		t.Fatalf("after the round: %+v", usage)
	}
}

// eventReadMeter counts the find and getMore commands of event reads and
// the bytes of their answers.
type eventReadMeter struct {
	mu      sync.Mutex
	trips   int
	fetched int
	cursors map[int64]bool
}

func (m *eventReadMeter) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
		if e.CommandName != "find" && e.CommandName != "getMore" {
			return
		}
		ns, _ := e.Reply.Lookup("cursor", "ns").StringValueOK()
		if !strings.HasSuffix(ns, "."+ConversationEventsCollection) {
			return
		}
		id, _ := e.Reply.Lookup("cursor", "id").Int64OK()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.trips, m.fetched = m.trips+1, m.fetched+len(e.Reply)
		if m.cursors == nil {
			m.cursors = map[int64]bool{}
		}
		if id != 0 {
			m.cursors[id] = true
		}
	}}
}

func (m *eventReadMeter) take() (trips, fetched int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	trips, fetched = m.trips, m.fetched
	m.trips, m.fetched, m.cursors = 0, 0, nil
	return trips, fetched
}

// pagePrefetchIsBounded: a page of large events fetches about the page,
// not the server's 16 MiB first batch; the live tail is one round trip.
func pagePrefetchIsBounded(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	const large = 512 << 10
	for seq := uint64(1); seq <= 40; seq++ {
		if err := store.InsertConversationEvent(ctx, storedEvent("large", seq, now, strings.Repeat("x", large))); err != nil {
			t.Fatal(err)
		}
	}
	// Mostly short events, every tenth of 1 MiB: a batch sized from the
	// short ones alone would carry several large ones past the page.
	for seq := uint64(1); seq <= 200; seq++ {
		size := 4 << 10
		if seq%10 == 0 {
			size = 1 << 20
		}
		if err := store.InsertConversationEvent(ctx, storedEvent("mixed", seq, now, strings.Repeat("x", size))); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertConversationEvent(ctx, storedEvent("tail", 1, now, "e")); err != nil {
		t.Fatal(err)
	}
	meter := &eventReadMeter{}
	reader := storeWith(t, store, "history-page-meter", meter.monitor())
	events, err := reader.ConversationEventsAfter(ctx, "large", 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	trips, fetched := meter.take()
	t.Logf("a page of %d events of %d B: %d B fetched in %d round trips", len(events), large, fetched, trips)
	if len(events) != 7 { // eight are just above the page
		t.Fatalf("a page of %d events, want 7", len(events))
	}
	if fetched > eventPageBytes+2*large || trips > 3 {
		t.Fatalf("a page of %d B fetched %d B in %d round trips, want at most the page and one event", eventPageBytes, fetched, trips)
	}
	if events, err = reader.ConversationEventsAfter(ctx, "mixed", 0, 200); err != nil || len(events) == 0 {
		t.Fatalf("mixed = %d events, %v", len(events), err)
	}
	trips, fetched = meter.take()
	t.Logf("a page of %d mixed events: %d B fetched in %d round trips", len(events), fetched, trips)
	if fetched > eventPageBytes+2<<20+64<<10 || trips > 6 {
		t.Fatalf("a page of mixed events fetched %d B in %d round trips, want at most the page and two large events", fetched, trips)
	}
	if events, err := reader.ConversationEventsAfter(ctx, "tail", 0, 200); err != nil || len(events) != 1 {
		t.Fatalf("tail = %v %v", events, err)
	}
	if trips, _ := meter.take(); trips != 1 {
		t.Fatalf("the live tail took %d round trips", trips)
	}
}

// withinLimitWaitsForGrowth: a quick use that stays above the limit while
// the estimate is within it does not estimate again at every check; the
// next estimate waits until the quick use grew by the room the estimate
// left.
func withinLimitWaitsForGrowth(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	historyBase(t, store, time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond))
	used := directUse(t, store)
	const room = 1 << 20
	setLimit(t, store, 1, used+room)
	keeper := quietKeeper(store)
	var quick atomic.Int64
	quick.Store(used + room + 64<<20) // MongoDB's own count, above the limit
	keeper.quickUse = func(context.Context) (int64, error) { return quick.Load(), nil }
	estimates := 0
	var last *HistoryEstimate
	check := func() {
		keeper.pass(ctx)
		keeper.mu.Lock()
		if keeper.estimate != last {
			estimates, last = estimates+1, keeper.estimate
		}
		keeper.mu.Unlock()
	}
	check()
	for range 5 { // stored events keep asking, one pass per check interval
		check()
	}
	if estimates != 1 {
		t.Fatalf("%d estimates at an unchanged quick use, want 1", estimates)
	}
	quick.Add(room - 1)
	check()
	if estimates != 1 {
		t.Fatalf("%d estimates before the growth reached the room, want 1", estimates)
	}
	quick.Add(1)
	check()
	if estimates != 2 {
		t.Fatalf("%d estimates after the growth reached the room, want 2", estimates)
	}
	if kept := eventCount(t, store, bson.M{}); kept != 10 {
		t.Fatalf("%d of 10 events kept within the limit", kept)
	}
}

// finishedSetsCostNothing: finishing the marked deletions looks only at the
// sets that still have documents: completed sets add no query, however
// many there are.
func finishedSetsCostNothing(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	const completed = 50
	for index := range completed + 2 {
		id := fmt.Sprintf("set%03d", index)
		c := conversation.Conversation{ID: id, OwnerID: "owner", IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox-" + id,
			Status: conversation.StatusStopped, Revision: 4, CreatedAt: now, UpdatedAt: now, ActivityAt: now, StoppedAt: &now, MessagesRemovedAt: &now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}}}}
		if index == completed+1 {
			c.MessagesRemovedAt = nil // not marked: its messages stay
		}
		if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
			t.Fatalf("insert %s = %v %v", id, inserted, err)
		}
		if index < completed {
			continue
		}
		payload := conversation.MessagePayload{ConversationID: id, MessageID: "m1", Ref: "r1", To: conversation.Primary, Delivery: conversation.DeliverySteer,
			Text: "t", IdempotencyKey: "k-" + id, Fingerprint: strings.Repeat("a", 64), CreatedAt: now}
		if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
			t.Fatalf("payload %s = %v %v", id, inserted, err)
		}
	}
	var queries atomic.Int64
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "find" || e.CommandName == "aggregate" {
			queries.Add(1)
		}
	}}
	if err := quietKeeper(storeWith(t, store, "history-finish-sets", monitor)).finishMarked(ctx); err != nil {
		t.Fatal(err)
	}
	// The floors left to delete, the marked sets left to delete, and the
	// portions of the one unfinished set: its documents and the empty
	// answer that ends them.
	if n := queries.Load(); n != 4 {
		t.Fatalf("%d queries with %d completed sets, want 4", n, completed)
	}
	for id, want := range map[string]int64{fmt.Sprintf("set%03d", completed): 0, fmt.Sprintf("set%03d", completed+1): 1} {
		if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx, bson.M{"conversation_id": id}); err != nil || count != want {
			t.Fatalf("messages of %s: %d %v, want %d", id, count, err, want)
		}
	}
}

// breakdownMatchesTheDocuments: the estimate sums on the server; its
// collections, categories and oldest records equal those read document by
// document with the rules of the breakdown.
func breakdownMatchesTheDocuments(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	historyBase(t, store, base)
	kinds := []struct {
		kind string
		data map[string]any
	}{
		{conversation.EventUserInput, map[string]any{"text": "u"}},
		{conversation.EventAgentTool, map[string]any{"name": "Bash"}},
		{conversation.EventAgentBackground, map[string]any{"task": "b"}},
		{conversation.EventAgentSubagent, map[string]any{"kind": "tool"}},
		{conversation.EventAgentSubagent, map[string]any{"kind": "text"}},
		{conversation.EventAgentOutputGap, map[string]any{"reason": "line_too_long"}},
	}
	for index, k := range kinds {
		e := storedEvent("open", uint64(11+index), base.Add(-time.Duration(index/3+1)*time.Minute), "") // three at each time
		e.Type, e.Data = k.kind, k.data
		if err := store.InsertConversationEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	accepted, requested, turn := base.Add(-2*time.Hour), base.Add(-time.Hour), "turn-1" // the oldest message record: an outcome
	if err := store.InsertMessageOutcome(ctx, conversation.Message{ConversationID: "open", ID: "m1", PayloadRef: "r1", To: conversation.Primary,
		State: conversation.MessageFailed, Delivery: conversation.DeliverySteer, Revision: 3, AcceptedAt: accepted, FinishedAt: &base}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOperationOutcome(ctx, conversation.Operation{ConversationID: "open", ID: "o1", Kind: conversation.OperationCancel, Role: conversation.Primary,
		State: conversation.OperationCompleted, TargetTurnID: &turn, RequestedAt: requested, CompletedAt: &base, Generation: 2,
		Answer: &conversation.OperationAnswer{Outcome: "accepted", At: base}}); err != nil {
		t.Fatal(err)
	}
	estimate, err := quietKeeper(store).estimateUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	categories := map[string]int64{}
	for _, name := range historyCollections {
		want := HistoryCollectionUsage{Name: name}
		cursor, err := store.database.Collection(name).Aggregate(ctx, mongo.Pipeline{{{Key: "$project", Value: bson.M{"size": bson.M{"$bsonSize": "$$ROOT"},
			"type": 1, "kind": 1, "data_kind": "$data.kind", "at": 1, "created_at": 1, "accepted_at": 1, "requested_at": 1}}}})
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			Size        int64      `bson:"size"`
			Type        string     `bson:"type"`
			Kind        string     `bson:"kind"`
			DataKind    string     `bson:"data_kind"`
			At          *time.Time `bson:"at"`
			CreatedAt   *time.Time `bson:"created_at"`
			AcceptedAt  *time.Time `bson:"accepted_at"`
			RequestedAt *time.Time `bson:"requested_at"`
		}
		if err := cursor.All(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			want.UsedBytes, want.Records = want.UsedBytes+row.Size, want.Records+1
			category, at := categoryService, row.CreatedAt
			switch name {
			case ConversationEventsCollection:
				category, at = categoryOther, row.At
				switch {
				case slices.Contains([]string{conversation.EventUserInput, conversation.EventMessage, conversation.EventMessageEdited, conversation.EventAgentNotice, conversation.EventAgentText, conversation.EventUserQuestion}, row.Type):
					category = categoryMessages
				case row.Type == conversation.EventAgentTool || row.Type == conversation.EventAgentBackground || row.Type == conversation.EventAgentSubagent && row.DataKind == "tool":
					category = categoryTools
				}
			case ConversationMessagesCollection:
				category = categoryMessages
				switch row.Kind {
				case messageOutcomeKind:
					at = row.AcceptedAt
				case operationOutcomeKind:
					at = row.RequestedAt
				case storageMarkerKind:
					category, at = categoryService, nil
				}
			}
			categories[category] += row.Size
			if at != nil && (want.OldestRecordAt == nil || at.Before(*want.OldestRecordAt)) {
				oldest := at.UTC()
				want.OldestRecordAt = &oldest
			}
		}
		got := estimate.Collections[slices.IndexFunc(estimate.Collections, func(c HistoryCollectionUsage) bool { return c.Name == name })]
		if got.UsedBytes != want.UsedBytes || got.Records != want.Records || !reflect.DeepEqual(got.OldestRecordAt, want.OldestRecordAt) {
			t.Fatalf("%s: estimated %+v, documents %+v", name, got, want)
		}
	}
	for _, category := range estimate.Categories {
		if category.UsedBytes != categories[category.Name] {
			t.Fatalf("category %s: estimated %d, documents %d (%v)", category.Name, category.UsedBytes, categories[category.Name], estimate.Categories)
		}
	}
	if categories[categoryTools] == 0 || categories[categoryOther] == 0 || categories[categoryService] == 0 {
		t.Fatalf("a category without documents: %v", categories)
	}
	// Steps of two documents, one ending between events of one time, resume
	// where the last one ended and read every document once.
	keeper := quietKeeper(store)
	keeper.stepDocs = 2
	stepped, err := keeper.estimateUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stepped.Collections, estimate.Collections) || !reflect.DeepEqual(stepped.Categories, estimate.Categories) {
		t.Fatalf("in steps of two: %+v %+v, whole: %+v %+v", stepped.Collections, stepped.Categories, estimate.Collections, estimate.Categories)
	}
}

// interleavedConversationsCountOnce: events of several conversations
// interleave in time, so their _id order differs from their time order. An
// estimate in small steps still reads every document exactly once.
func interleavedConversationsCountOnce(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	conversations := []string{"c", "a", "b"} // time order unlike _id order
	for seq := uint64(1); seq <= 40; seq++ {
		for index, id := range conversations {
			at := base.Add(time.Duration(3*int(seq)+index) * time.Second)
			if err := store.InsertConversationEvent(ctx, storedEvent(id, seq, at, strings.Repeat("e", int(seq)))); err != nil {
				t.Fatal(err)
			}
		}
	}
	stored, err := store.sumSizes(ctx, ConversationEventsCollection, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	keeper := quietKeeper(store)
	for _, step := range []int{1, 4, 7, 50} {
		keeper.stepDocs = step
		for run := range 3 { // the encoding of a request must not matter
			estimate, err := keeper.estimateUse(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if events := estimate.Collections[0]; events.Records != 120 || events.UsedBytes != stored {
				t.Fatalf("steps of %d, run %d: %d records of %d B, stored 120 of %d B", step, run, events.Records, events.UsedBytes, stored)
			}
		}
	}
}
