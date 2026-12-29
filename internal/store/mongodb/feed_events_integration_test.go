//go:build integration

package mongodb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// feedJournal stores events of one conversation directly, in seq order.
type feedJournal struct {
	t      *testing.T
	store  *Store
	id     string
	seq    uint64
	at     time.Time
	events []any
}

func (j *feedJournal) add(event conversation.Event) uint64 {
	j.seq++
	j.at = j.at.Add(time.Millisecond)
	event.ConversationID, event.Seq, event.At = j.id, j.seq, j.at
	j.events = append(j.events, conversationEventDocument{ID: eventDocumentID(j.id, j.seq), Event: event})
	return j.seq
}

func (j *feedJournal) flush() {
	j.t.Helper()
	if len(j.events) == 0 {
		return
	}
	if _, err := j.store.database.Collection(ConversationEventsCollection).InsertMany(j.t.Context(), j.events); err != nil {
		j.t.Fatal(err)
	}
	j.events = j.events[:0]
}

func participant(eventType string, scope mobilefeed.TurnScope, data map[string]any) conversation.Event {
	return conversation.Event{Type: eventType, Role: scope.Role, Agent: "claude", Generation: scope.Generation, ExecutionID: scope.ExecutionID,
		TurnID: scope.TurnID, Data: data}
}

// explained is what explain(executionStats) reports for one feed read.
type explained struct {
	keys, docs int
}

func explainFeedQuery(t *testing.T, store *Store, query feedQuery) explained {
	t.Helper()
	command := bson.D{{Key: "find", Value: ConversationEventsCollection}, {Key: "filter", Value: query.filter}, {Key: "limit", Value: query.limit},
		{Key: "hint", Value: query.hint}}
	if query.sort != nil {
		command = append(command, bson.E{Key: "sort", Value: query.sort})
	}
	var result struct {
		Stats struct {
			Keys int `bson:"totalKeysExamined"`
			Docs int `bson:"totalDocsExamined"`
		} `bson:"executionStats"`
	}
	if err := store.database.RunCommand(t.Context(), bson.D{{Key: "explain", Value: command}, {Key: "verbosity", Value: "executionStats"}}).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return explained{keys: result.Stats.Keys, docs: result.Stats.Docs}
}

// tracedRead runs one store read and explains every query it sent; each
// must examine at most bound keys and documents.
func tracedRead(t *testing.T, store *Store, name string, bound int, read func() error) {
	t.Helper()
	var queries []feedQuery
	store.feedTrace = func(query feedQuery) { queries = append(queries, query) }
	err := read()
	store.feedTrace = nil
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for _, query := range queries {
		if got := explainFeedQuery(t, store, query); got.keys > bound || got.docs > bound {
			t.Errorf("%s: examined %d keys and %d documents, bound %d: %v", name, got.keys, got.docs, bound, query.filter)
		}
	}
}

func readyFeedStore(t *testing.T) *Store {
	t.Helper()
	store := pairMongoStore(t)
	if err := store.BuildFeedIndexes(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store
}

// Every feed read is one window by seq or seeks of limit 1 on its index: a
// thousand edits of a message, a thousand statuses between a tool's start
// and its process's end, a tool id reused in five hundred other turns and a
// thousand plan snapshots cost the reads nothing more. A legacy terminal
// status closes like the current one.
func TestFeedReadsAreBoundedByTheirIndex(t *testing.T) {
	store := readyFeedStore(t)
	ctx := t.Context()
	j := &feedJournal{t: t, store: store, id: "feed-heavy", at: time.Now().UTC().Truncate(time.Millisecond)}
	turn := mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1", TurnID: "turn-1"}
	tool := mobilefeed.ToolSeries{ToolID: "toolu_1", Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1"}
	j.add(conversation.Event{Type: conversation.EventConversationStatus, Data: map[string]any{"status": "active", "reason": "sandbox_ready"}})
	firstQuestion := j.add(conversation.Event{Type: conversation.EventUserQuestion, Data: map[string]any{"question_id": int64(7), "phase": "asked"}})
	for range 500 {
		j.add(conversation.Event{Type: conversation.EventUserInput, Data: map[string]any{"question_id": int64(7)}})
	}
	lastQuestion := j.add(conversation.Event{Type: conversation.EventUserQuestion, Data: map[string]any{"question_id": int64(7), "phase": "answered"}})
	origin := j.add(conversation.Event{Type: conversation.EventUserInput, Data: map[string]any{"message_id": "m1", "to": "primary", "text": "first", "delivery": "steer"}})
	var edit uint64
	for revision := 2; revision <= 1001; revision++ {
		edit = j.add(conversation.Event{Type: conversation.EventMessageEdited, Data: map[string]any{"message_id": "m1", "revision": revision, "text": fmt.Sprint("text ", revision)}})
	}
	j.add(conversation.Event{Type: conversation.EventMessageSending, Data: map[string]any{"message_id": "m1", "to": "primary"}})
	j.add(conversation.Event{Type: conversation.EventMessageRequeued, Data: map[string]any{"message_id": "m1", "to": "primary"}})
	j.add(conversation.Event{Type: conversation.EventMessageSending, Data: map[string]any{"message_id": "m1", "to": "primary"}})
	delivered := j.add(conversation.Event{Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "m1", "to": "primary", "turn_id": "turn-1"}})
	started := j.add(participant(conversation.EventAgentTurn, turn, map[string]any{"phase": "started"}))
	start := j.add(participant(conversation.EventAgentTool, turn, map[string]any{"tool_id": "toolu_1", "name": "Bash", "phase": "started"}))
	for range 1000 {
		j.add(participant(conversation.EventAgentStatus, mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1"}, map[string]any{"state": "waiting", "reason": "approval"}))
	}
	exited := j.add(participant(conversation.EventAgentStatus, mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1"}, map[string]any{"state": "exited"}))
	var firstOther, lastOther uint64
	for index := range 500 {
		other := mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1", TurnID: fmt.Sprint("turn-other-", index)}
		seq := j.add(participant(conversation.EventAgentTool, other, map[string]any{"tool_id": "toolu_1", "name": "Bash", "phase": "started"}))
		firstOther = cmp.Or(firstOther, seq)
		lastOther = j.add(participant(conversation.EventAgentTool, other, map[string]any{"tool_id": "toolu_1", "name": "Bash", "phase": "completed", "output": "ok"}))
	}
	var plan uint64
	for index := range 1000 {
		plan = j.add(participant(conversation.EventAgentTodo, turn, map[string]any{"items": []any{map[string]any{"text": fmt.Sprint("step ", index), "status": "pending"}}}))
	}
	legacyEnd := j.add(conversation.Event{Type: legacyPairStatus, Data: map[string]any{"status": "stopped"}})
	newProcess := j.add(participant(conversation.EventAgentProcess, mobilefeed.TurnScope{Role: conversation.Primary, Generation: 2, ExecutionID: "exec-2"}, map[string]any{"reason": "restart"}))
	gap := j.add(participant(conversation.EventAgentOutputGap, mobilefeed.TurnScope{Role: conversation.Primary, Generation: 2, ExecutionID: "exec-2"}, map[string]any{"reason": "lost"}))
	ended := j.add(participant(conversation.EventAgentTurn, turn, map[string]any{"phase": "completed", "status": "completed"}))
	j.flush()

	floor, through, err := store.FeedBounds(ctx, j.id)
	if err != nil || floor != 0 || through != ended {
		t.Fatalf("bounds = %d %d %v, want 0 %d", floor, through, err, ended)
	}
	expect := func(name string, event *mobilefeed.Event, seq uint64) {
		t.Helper()
		if seq == 0 && event != nil || seq != 0 && (event == nil || event.Seq != seq) {
			t.Fatalf("%s = %+v, want seq %d", name, event, seq)
		}
		if event != nil && event.Bytes == 0 {
			t.Fatalf("%s has no size", name)
		}
	}
	var event *mobilefeed.Event
	read := func(name string, bound int, seq uint64, call func() (*mobilefeed.Event, error)) {
		t.Helper()
		tracedRead(t, store, name, bound, func() (err error) { event, err = call(); return err })
		expect(name, event, seq)
	}
	read("first question phase", 2, firstQuestion, func() (*mobilefeed.Event, error) {
		return store.FeedQuestionEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, 7, 0, through, false)
	})
	read("latest question phase", 2, lastQuestion, func() (*mobilefeed.Event, error) {
		return store.FeedQuestionEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, 7, 0, through, true)
	})
	read("message origin", 3, origin, func() (*mobilefeed.Event, error) {
		return store.FeedMessageEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, "m1", []string{conversation.EventUserInput, conversation.EventMessage, conversation.EventSandboxMessage}, 0, through, false)
	})
	read("latest edit", 2, edit, func() (*mobilefeed.Event, error) {
		return store.FeedMessageEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, "m1", []string{conversation.EventMessageEdited}, 0, through, true)
	})
	read("latest delivery", 6, delivered, func() (*mobilefeed.Event, error) {
		return store.FeedMessageEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, "m1", []string{conversation.EventMessageSending, conversation.EventMessageDelivered, conversation.EventMessageDropped,
			conversation.EventMessageUnknown, conversation.EventMessageRequeued}, 0, through, true)
	})
	read("an edit at a boundary before the latest", 2, edit-1, func() (*mobilefeed.Event, error) {
		return store.FeedMessageEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, "m1", []string{conversation.EventMessageEdited}, 0, edit-1, true)
	})
	tracedRead(t, store, "tool proof window", 100, func() error {
		events, err := store.FeedToolWindow(ctx, mobilefeed.NewBudget(32<<20), j.id, 0, through, 100)
		if err == nil && (len(events) != 100 || events[0].Seq != through) {
			t.Fatal(len(events))
		}
		return err
	})
	tracedRead(t, store, "open tool proofs", 6, func() error {
		events, err := store.FeedOpenProofs(ctx, mobilefeed.NewBudget(32<<20), j.id, []uint64{start, firstOther, lastOther})
		if err == nil && len(events) != 3 {
			t.Fatal(len(events))
		}
		return err
	})
	tracedRead(t, store, "has next tool", 2, func() error {
		found, err := store.FeedHasNextTool(ctx, mobilefeed.NewBudget(32<<20), j.id, tool, start, through)
		if err == nil && !found {
			t.Fatal("missing next tool")
		}
		return err
	})
	read("the tool's next event", 2, firstOther, func() (*mobilefeed.Event, error) {
		return store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(32<<20), j.id, tool, start, 0, through, false)
	})
	read("no next event before the reuse", 1, 0, func() (*mobilefeed.Event, error) {
		return store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(32<<20), j.id, tool, start, 0, exited, false)
	})
	read("the series past five hundred turns", 2, lastOther, func() (*mobilefeed.Event, error) {
		return store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(32<<20), j.id, tool, plan, 0, through, true)
	})
	read("the tool's start", 2, start, func() (*mobilefeed.Event, error) {
		return store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(32<<20), j.id, tool, start+1, 0, through, true)
	})
	read("process ended", 6, exited, func() (*mobilefeed.Event, error) {
		return store.FeedClosingEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, mobilefeed.ClosingProcessEnded, conversation.Primary, start, through)
	})
	read("new process", 2, newProcess, func() (*mobilefeed.Event, error) {
		return store.FeedClosingEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, mobilefeed.ClosingNewProcess, conversation.Primary, start, through)
	})
	read("conversation ended (legacy name)", 3, legacyEnd, func() (*mobilefeed.Event, error) {
		return store.FeedClosingEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, mobilefeed.ClosingConversationEnded, "", start, through)
	})
	read("output gap", 2, gap, func() (*mobilefeed.Event, error) {
		return store.FeedClosingEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, mobilefeed.ClosingOutputGap, conversation.Primary, start, through)
	})
	read("no process end before it", 6, 0, func() (*mobilefeed.Event, error) {
		return store.FeedClosingEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, mobilefeed.ClosingProcessEnded, conversation.Primary, start, exited-1)
	})
	read("turn started", 2, started, func() (*mobilefeed.Event, error) {
		return store.FeedTurnEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, turn, conversation.EventAgentTurn, "started", 0, through, false)
	})
	read("turn completed", 3, ended, func() (*mobilefeed.Event, error) {
		return store.FeedTurnEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, turn, conversation.EventAgentTurn, "completed", start, through, false)
	})
	read("latest plan", 2, plan, func() (*mobilefeed.Event, error) {
		return store.FeedTurnEvent(ctx, mobilefeed.NewBudget(32<<20), j.id, turn, conversation.EventAgentTodo, "", 0, through, true)
	})
	var more bool
	var page []mobilefeed.Event
	tracedRead(t, store, "the page's tools", 9, func() (err error) {
		page, more, err = store.FeedToolEvents(ctx, mobilefeed.NewBudget(32<<20), j.id, []string{"toolu_1"}, 0, through, 8)
		return err
	})
	if !more || page != nil {
		t.Fatalf("a reused id read with the page: %d events, more %v", len(page), more)
	}
	var window []mobilefeed.Event
	tracedRead(t, store, "window", 200, func() (err error) {
		window, err = store.FeedWindow(ctx, mobilefeed.NewBudget(32<<20), j.id, 0, through, 200, true)
		return err
	})
	if len(window) != 200 || window[0].Seq != through || window[199].Seq != through-199 {
		t.Fatalf("window = %d events from %d", len(window), window[0].Seq)
	}
}

// seriesOf is the series of a tool event as the feed reads it.
func seriesOf(event mobilefeed.Event) mobilefeed.ToolSeries {
	toolID, _ := event.Data["tool_id"].(string)
	return mobilefeed.ToolSeries{ToolID: toolID, Role: event.Role, Generation: event.Generation, ExecutionID: event.ExecutionID}
}

// The page's batched read and the seeks give the same neighbours: across
// roles, generations and executions sharing an id, repeated starts and
// results, a result in another turn, an event of an unknown phase (seen
// through), events without a full series (in none), and inside the
// bounds (above, through] of a floor and a boundary. A batch cut by its
// limit (events after through counted too) changes how a neighbour is
// found, never which.
func TestFeedToolBatchFindsTheNeighboursSeeksFind(t *testing.T) {
	store := readyFeedStore(t)
	ctx := t.Context()
	j := &feedJournal{t: t, store: store, id: "feed-series", at: time.Now().UTC().Truncate(time.Millisecond)}
	scope := func(role conversation.Role, generation int, execution, turn string) mobilefeed.TurnScope {
		return mobilefeed.TurnScope{Role: role, Generation: generation, ExecutionID: execution, TurnID: turn}
	}
	add := func(id, phase string, where mobilefeed.TurnScope) uint64 {
		return j.add(participant(conversation.EventAgentTool, where, map[string]any{"tool_id": id, "phase": phase}))
	}
	p, peer := conversation.Primary, conversation.Peer
	start := add("a", "started", scope(p, 1, "e1", "t1"))
	add("a", "started", scope(peer, 1, "e1", "t1"))
	add("a", "progress", scope(p, 1, "e1", "t1"))
	crossed := add("a", "completed", scope(p, 1, "e1", "t2"))
	add("a", "started", scope(p, 1, "e2", "t3"))
	again := add("a", "started", scope(p, 1, "e1", "t1"))
	third := add("a", "started", scope(p, 1, "e1", "t1"))
	result := add("a", "completed", scope(p, 1, "e1", "t1"))
	unpaired := add("a", "completed", scope(p, 1, "e1", "t1"))
	add("a", "started", scope(p, 2, "e1", "t1"))
	add("b", "started", scope(p, 1, "", "t1"))
	add("", "started", scope(p, 1, "e1", "t1"))
	add("b", "completed", scope(p, 1, "e1", "t1"))
	add("a", "completed", scope(peer, 1, "e1", "t9"))
	j.flush()
	through := j.seq

	all, err := store.FeedWindow(ctx, mobilefeed.NewBudget(32<<20), j.id, 0, through, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	seek := func(event mobilefeed.Event, above, through uint64, before bool) uint64 {
		t.Helper()
		found, err := store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(1<<20), j.id, seriesOf(event), event.Seq, above, through, before)
		if err != nil {
			t.Fatal(err)
		}
		if found == nil {
			return 0
		}
		return found.Seq
	}
	for _, c := range []struct {
		name           string
		seq, want      uint64
		before         bool
		above, through uint64
	}{
		{"a start's next skips another role and an unknown phase", start, crossed, false, 0, through},
		{"a result's previous is that start", crossed, start, true, 0, through},
		{"a repeated start's next is the next start", again, third, false, 0, through},
		{"the last start's next is its result", third, result, false, 0, through},
		{"a later result's previous is a result", unpaired, result, true, 0, through},
		{"nothing past through", third, 0, false, 0, third},
		{"nothing at or below above", crossed, 0, true, start, through},
	} {
		if got := seek(all[c.seq-1], c.above, c.through, c.before); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if _, err := store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(1<<20), j.id, mobilefeed.ToolSeries{ToolID: "b", Role: p, Generation: 1}, 1, 0, through, false); err == nil {
		t.Fatal("a series without an execution was read")
	}

	ids := []string{"a", "b"}
	for _, bounds := range [][2]uint64{{0, through}, {3, through}, {0, result}, {again, unpaired}} {
		above, upper := bounds[0], bounds[1]
		proofs, more, err := store.FeedToolEvents(ctx, mobilefeed.NewBudget(32<<20), j.id, ids, above, upper, 100)
		if err != nil || more {
			t.Fatalf("batch: %v %v", err, more)
		}
		if _, more, _ := store.FeedToolEvents(ctx, mobilefeed.NewBudget(32<<20), j.id, ids, above, upper, 3); !more {
			t.Fatal("a batch over its limit is not reported")
		}
		batched := func(event mobilefeed.Event, before bool) uint64 {
			var found uint64
			for _, proof := range proofs {
				if seriesOf(proof) != seriesOf(event) {
					continue
				}
				if !before && proof.Seq > event.Seq {
					return proof.Seq
				}
				if before && proof.Seq < event.Seq {
					found = proof.Seq
				}
			}
			return found
		}
		for _, event := range all {
			if !seriesOf(event).Complete() || !slices.Contains(FeedToolPhases, event.Data["phase"].(string)) {
				continue
			}
			for _, before := range []bool{false, true} {
				if got, want := batched(event, before), seek(event, above, upper, before); got != want {
					t.Errorf("(%d, %d] seq %d before %v: batch %d, seeks %d", above, upper, event.Seq, before, got, want)
				}
			}
		}
	}
}

var quickFeedBuild = FeedIndexBuild{Attempt: time.Minute, Pause: 10 * time.Millisecond, MaxPause: 20 * time.Millisecond}

func feedIndexNames(t *testing.T, store *Store) map[string]bson.D {
	t.Helper()
	cursor, err := store.database.Collection(ConversationEventsCollection).Indexes().List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var listed []struct {
		Name string `bson:"name"`
		Key  bson.D `bson:"key"`
	}
	if err := cursor.All(t.Context(), &listed); err != nil {
		t.Fatal(err)
	}
	names := map[string]bson.D{}
	for _, entry := range listed {
		names[entry.Name] = entry.Key
	}
	return names
}

// The feed's indexes are not part of the schema a start creates; every
// start makes them ready through createIndexes, which is quick for built
// ones. An index of a feed name with another definition is never dropped
// and keeps the feed unavailable.
func TestFeedIndexesAreBuiltApartFromTheSchema(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	if listed, err := store.listFeedIndexes(ctx); listed != 0 || err != nil || store.FeedReady() {
		t.Fatalf("a fresh schema: %d feed indexes listed, %v", listed, err)
	}
	var states []string
	logger := slog.New(recordStates{&states})
	store.KeepFeedIndexes(ctx, logger, quickFeedBuild)
	if !store.FeedReady() || !slices.Equal(states, []string{"building", "ready"}) {
		t.Fatalf("after the build: ready %v, logged %v", store.FeedReady(), states)
	}
	names := feedIndexNames(t, store)
	for _, name := range []string{feedMessageIndex, feedToolIndex, feedClosingIndex, feedTurnIndex, feedQuestionIndex} {
		if names[name] == nil {
			t.Fatalf("%s is not listed after the build: %v", name, names)
		}
	}
	// A later start over the same database confirms them the same way.
	other := &Store{client: store.client, database: store.database}
	states = nil
	other.KeepFeedIndexes(ctx, logger, quickFeedBuild)
	if !other.FeedReady() || !slices.Equal(states, []string{"building", "ready"}) {
		t.Fatalf("a later start: ready %v, logged %v", other.FeedReady(), states)
	}

	for name, conflict := range map[string]mongo.IndexModel{
		"keys": {Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "type", Value: 1}}, Options: options.Index().SetName(feedTurnIndex)},
		"key order": {Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "role", Value: 1}, {Key: "generation", Value: 1}, {Key: "execution_id", Value: 1},
			{Key: "type", Value: 1}, {Key: "turn_id", Value: 1}, {Key: "seq", Value: 1}},
			Options: options.Index().SetName(feedTurnIndex).SetPartialFilterExpression(bson.D{{Key: "type", Value: bson.D{{Key: "$in", Value: bson.A{conversation.EventAgentTurn, conversation.EventAgentTodo}}}}})},
		"partial filter": {Keys: feedIndexes()[3].Keys, Options: options.Index().SetName(feedTurnIndex).SetPartialFilterExpression(bson.D{{Key: "type", Value: conversation.EventAgentTurn}})},
		"option": {Keys: feedIndexes()[3].Keys, Options: options.Index().SetName(feedTurnIndex).SetHidden(true).
			SetPartialFilterExpression(bson.D{{Key: "type", Value: bson.D{{Key: "$in", Value: bson.A{conversation.EventAgentTurn, conversation.EventAgentTodo}}}}})},
	} {
		t.Run(name, func(t *testing.T) {
			conflicting := pairMongoStore(t)
			if _, err := conflicting.database.Collection(ConversationEventsCollection).Indexes().CreateOne(ctx, conflict); err != nil {
				t.Fatal(err)
			}
			before := feedIndexNames(t, conflicting)[feedTurnIndex]
			var states []string
			conflicting.KeepFeedIndexes(ctx, slog.New(recordStates{&states}), quickFeedBuild)
			if err := conflicting.BuildFeedIndexes(ctx); !errors.Is(err, errFeedIndexDefinition) || conflicting.FeedReady() || !slices.Equal(states, []string{"building", "failed"}) {
				t.Fatalf("ready %v, build %v, logged %v", conflicting.FeedReady(), err, states)
			}
			names := feedIndexNames(t, conflicting)
			if !sameDocument(names[feedTurnIndex], before) || names[feedMessageIndex] != nil {
				t.Fatalf("the conflicting index was replaced or a build started: %v", names)
			}
		})
	}
}

// fillFeedJournal stores count tool starts that every feed index covers.
func fillFeedJournal(t *testing.T, store *Store, id string, count int) {
	t.Helper()
	j := &feedJournal{t: t, store: store, id: id, at: time.Now().UTC()}
	for index := range count {
		j.add(conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Generation: 1, ExecutionID: "e", TurnID: "t",
			Data: map[string]any{"tool_id": fmt.Sprint("toolu_", index), "phase": "started", "message_id": fmt.Sprint("m", index)}})
		if len(j.events) == 5000 {
			j.flush()
		}
	}
	j.flush()
}

// indexBuildRunning reports a build of the store's conversation_events
// indexes in mongod right now.
func indexBuildRunning(t *testing.T, store *Store) bool {
	t.Helper()
	cursor, err := store.client.Database("admin").Aggregate(context.Background(), mongo.Pipeline{
		{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}}}},
		{{Key: "$match", Value: bson.D{{Key: "ns", Value: store.database.Name() + "." + ConversationEventsCollection},
			{Key: "desc", Value: bson.D{{Key: "$regex", Value: "^IndexBuildsCoordinator"}}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var ops []bson.Raw
	if err := cursor.All(context.Background(), &ops); err != nil {
		t.Fatal(err)
	}
	return len(ops) > 0
}

// A build in progress is already listed with its definition; a worker that
// starts meanwhile joins it and is never ready while a build of the
// collection is running. The test does not need to see the build running
// (a fast disk may end it first); it only never sees both at once.
func TestFeedIndexesAreNotReadyWhileTheirBuildRuns(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	fillFeedJournal(t, store, "feed-held", 200_000)
	first := make(chan error, 1)
	go func() { first <- (&Store{client: store.client, database: store.database}).BuildFeedIndexes(ctx) }()
	for {
		listed, err := store.listFeedIndexes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if listed == len(feedIndexes()) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	joined := &Store{client: store.client, database: store.database}
	done := make(chan struct{})
	go func() {
		joined.KeepFeedIndexes(ctx, slog.New(recordStates{new([]string)}), quickFeedBuild)
		close(done)
	}()
	watched := 0
	for {
		ready := joined.FeedReady()
		running := indexBuildRunning(t, store)
		if ready && running {
			t.Fatal("a worker reported the feed ready while its indexes were still building")
		}
		if !running {
			break
		}
		watched++
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the joined worker did not end after the build")
	}
	if err := <-first; err != nil || !joined.FeedReady() {
		t.Fatalf("first build %v, joined ready %v", err, joined.FeedReady())
	}
	t.Logf("the build was seen running %d times", watched)
}

// A build whose attempt ended part way is finished by the next call: the
// local worker ends, mongod may go on, and readiness comes only from the
// call that succeeded.
func TestFeedIndexBuildIsFinishedByTheNextCall(t *testing.T) {
	store := pairMongoStore(t)
	fillFeedJournal(t, store, "feed-build", 50_000)
	interrupted, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	err := store.BuildFeedIndexes(interrupted)
	cancel()
	if err != nil && store.FeedReady() {
		t.Fatalf("an attempt of 5 ms failed (%v) and left the feed ready", err)
	}
	var states []string
	store.KeepFeedIndexes(t.Context(), slog.New(recordStates{&states}), quickFeedBuild)
	if !store.FeedReady() || !slices.Equal(states, []string{"building", "ready"}) {
		t.Fatalf("after an interrupted build: ready %v, logged %v", store.FeedReady(), states)
	}
}

// Failing attempts log once per reason; the worker ends at once, also in
// its pause, both with its context (the start of a stop) and with the
// store's mutation fence.
func TestFeedIndexWorkerEndsWithItsContextOrTheFence(t *testing.T) {
	for _, stop := range []string{"context", "fence"} {
		t.Run(stop, func(t *testing.T) {
			store := pairMongoStore(t)
			fence, loseFence := context.WithCancel(context.Background())
			defer loseFence()
			store.mutationCtx = fence
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var states []string
			done := make(chan struct{})
			go func() {
				// Every attempt runs out of its budget; pauses grow to an hour.
				store.KeepFeedIndexes(ctx, slog.New(recordStates{&states}), FeedIndexBuild{Attempt: time.Nanosecond, Pause: 5 * time.Millisecond, MaxPause: time.Hour})
				close(done)
			}()
			time.Sleep(200 * time.Millisecond)
			if stop == "context" {
				cancel()
			} else {
				loseFence()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the worker did not end")
			}
			if store.FeedReady() || !slices.Equal(states, []string{"building", "failed"}) {
				t.Fatalf("ready %v, logged %v", store.FeedReady(), states)
			}
		})
	}
}

// recordStates keeps the state attribute of every logged record.
type recordStates struct{ states *[]string }

func (recordStates) Enabled(context.Context, slog.Level) bool { return true }
func (r recordStates) Handle(_ context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "state" {
			*r.states = append(*r.states, attr.Value.String())
		}
		return true
	})
	return nil
}
func (r recordStates) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r recordStates) WithGroup(string) slog.Handler      { return r }

// Every read spends the answer's budget by the documents it read, counted
// before decoding: a window stops before a document that does not fit and
// returns what it read; a seek or a prefix read returns nothing; documents
// a prefix read drops after reading are spent too; the page's tool read
// reads only the fields of its proof. No read runs without a limit.
func TestFeedReadsSpendTheAnswersBudget(t *testing.T) {
	store := readyFeedStore(t)
	ctx := t.Context()
	j := &feedJournal{t: t, store: store, id: "feed-budget", at: time.Now().UTC().Truncate(time.Millisecond)}
	turn := mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1", TurnID: "turn-1"}
	large := strings.Repeat("x", 1<<20)
	for index := range 5 {
		j.add(participant(conversation.EventAgentTool, turn, map[string]any{"tool_id": fmt.Sprint("toolu_", index), "phase": "started", "input": large}))
	}
	j.flush()

	budget := mobilefeed.NewBudget(5 << 19) // two and a half events
	window, err := store.FeedWindow(ctx, budget, j.id, 0, j.seq, 5, true)
	if !errors.Is(err, mobilefeed.ErrBudget) || len(window) != 2 || window[0].Seq != 5 || window[1].Seq != 4 || budget.Left() >= 1<<20 {
		t.Fatalf("window over the budget: %d events, %v, left %d", len(window), err, budget.Left())
	}
	spent := 5<<19 - budget.Left()
	if spent != window[0].Bytes+window[1].Bytes || window[0].Bytes < 1<<20 {
		t.Fatalf("spent %d for events of %d and %d bytes", spent, window[0].Bytes, window[1].Bytes)
	}
	if event, err := store.FeedToolNeighbour(ctx, budget, j.id, mobilefeed.ToolSeries{ToolID: "toolu_0", Role: turn.Role, Generation: 1, ExecutionID: "exec-1"}, 0, 0, j.seq, false); !errors.Is(err, mobilefeed.ErrBudget) || event != nil {
		t.Fatalf("a seek over the budget: %+v %v", event, err)
	}

	// The events outside the range are dropped after reading; they are
	// spent.
	budget = mobilefeed.NewBudget(32 << 20)
	dropped, more, err := store.FeedToolEvents(ctx, budget, j.id, []string{"toolu_0"}, j.seq, j.seq, 4)
	if err != nil || more || len(dropped) != 0 || budget.Left() == 32<<20 {
		t.Fatalf("a dropped event: %d events, %v, spent %d", len(dropped), err, 32<<20-budget.Left())
	}

	// The page's tool read reads proofs, not bodies; the bodies are read
	// by seq.
	budget = mobilefeed.NewBudget(32 << 20)
	proofs, more, err := store.FeedToolEvents(ctx, budget, j.id, []string{"toolu_0", "toolu_1", "toolu_2", "toolu_3", "toolu_4"}, 0, j.seq, 8)
	if err != nil || more || len(proofs) != 5 || 32<<20-budget.Left() > 4<<10 {
		t.Fatalf("proofs: %d events, %v, spent %d", len(proofs), err, 32<<20-budget.Left())
	}
	if proofs[0].Data["tool_id"] != "toolu_0" || proofs[0].Data["phase"] != "started" || proofs[0].Data["input"] != nil || proofs[0].TurnID != "turn-1" {
		t.Fatalf("a proof: %+v", proofs[0])
	}
	bodies, err := store.FeedEventsAt(ctx, budget, j.id, []uint64{2, 4})
	if err != nil || len(bodies) != 2 || bodies[0].Seq != 2 || bodies[1].Data["input"] != large {
		t.Fatalf("bodies: %d, %v", len(bodies), err)
	}
	if bodies, err := store.FeedEventsAt(ctx, mobilefeed.NewBudget(1<<20), j.id, []uint64{1, 2}); !errors.Is(err, mobilefeed.ErrBudget) || bodies != nil {
		t.Fatalf("bodies over the budget: %d, %v", len(bodies), err)
	}

	var queries []feedQuery
	store.feedTrace = func(query feedQuery) { queries = append(queries, query) }
	_, err = store.FeedWindow(ctx, mobilefeed.NewBudget(32<<20), j.id, 0, j.seq, 0, true)
	store.feedTrace = nil
	if err == nil || len(queries) != 0 {
		t.Fatalf("a read of limit 0: %v, %d queries", err, len(queries))
	}
}

// A tool's neighbour stays inside (above, through] both ways: forward
// above a later above, backward below an earlier through.
func TestFeedToolNeighbourKeepsBothBounds(t *testing.T) {
	store := readyFeedStore(t)
	ctx := t.Context()
	j := &feedJournal{t: t, store: store, id: "feed-bounds", at: time.Now().UTC().Truncate(time.Millisecond)}
	turn := mobilefeed.TurnScope{Role: conversation.Primary, Generation: 1, ExecutionID: "exec-1", TurnID: "turn-1"}
	tool := mobilefeed.ToolSeries{ToolID: "toolu_1", Role: turn.Role, Generation: 1, ExecutionID: "exec-1"}
	first := j.add(participant(conversation.EventAgentTool, turn, map[string]any{"tool_id": "toolu_1", "phase": "started"}))
	second := j.add(participant(conversation.EventAgentTool, turn, map[string]any{"tool_id": "toolu_1", "phase": "completed"}))
	third := j.add(participant(conversation.EventAgentTool, turn, map[string]any{"tool_id": "toolu_1", "phase": "completed"}))
	j.flush()
	for _, c := range []struct {
		name                      string
		seq, above, through, want uint64
		before                    bool
	}{
		{"forward", first, 0, third, second, false},
		{"forward above a later above", first, second, third, third, false},
		{"forward through an earlier through", first, 0, first, 0, false},
		{"backward", third, 0, third, second, true},
		{"backward below an earlier through", third, 0, first, first, true},
		{"backward above above", third, first, third, second, true},
		{"backward above everything", second, first, third, 0, true},
		{"backward from zero", 0, 0, third, 0, true},
	} {
		event, err := store.FeedToolNeighbour(ctx, mobilefeed.NewBudget(1<<20), j.id, tool, c.seq, c.above, c.through, c.before)
		if err != nil || c.want == 0 && event != nil || c.want != 0 && (event == nil || event.Seq != c.want) {
			t.Errorf("%s: %+v %v, want %d", c.name, event, err, c.want)
		}
	}
}

// The feed reads the stored floor, not this process's copy: a floor
// another Manager raised is seen at once.
func TestFeedReadsTheStoredFloor(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	store.rememberFloor("feed-floor", 0)
	other := &Store{client: store.client, database: store.database}
	if err := other.raiseEventFloor(ctx, "feed-floor", 7); err != nil {
		t.Fatal(err)
	}
	floor, err := store.FeedFloor(ctx, "feed-floor")
	if err != nil || floor != 7 {
		t.Fatalf("floor = %d %v, want 7", floor, err)
	}
	floor, through, err := store.FeedBounds(ctx, "feed-floor")
	if err != nil || floor != 7 || through != 7 {
		t.Fatalf("bounds = %d %d %v, want 7 7", floor, through, err)
	}
}
