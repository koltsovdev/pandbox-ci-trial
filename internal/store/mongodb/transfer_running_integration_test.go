//go:build integration

package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// asEarlierRelease rewrites the stored conversations to what the release
// before the transfer would have stored at this moment: its names, its
// expiry fields, its validators and indexes, no field it did not know. It is
// a fixture of a live base for that release, not a way back.
func asEarlierRelease(t *testing.T, store *Store) {
	t.Helper()
	ctx, db := t.Context(), store.database
	expiry := time.Now().UTC().Add(30 * 24 * time.Hour)
	unvalidated := func(name string) {
		if err := db.RunCommand(ctx, bson.D{{Key: "collMod", Value: name}, {Key: "validator", Value: bson.M{}}}).Err(); err != nil {
			t.Fatal(err)
		}
		if err := db.Collection(name).Indexes().DropAll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rewrite := func(name string, change func(bson.M)) {
		cursor, err := db.Collection(name).Find(ctx, bson.M{})
		if err != nil {
			t.Fatal(err)
		}
		var documents []bson.M
		if err := cursor.All(ctx, &documents); err != nil {
			t.Fatal(err)
		}
		for _, document := range documents {
			change(document)
			if _, err := db.Collection(name).ReplaceOne(ctx, bson.M{"_id": document["_id"]}, document); err != nil {
				t.Fatal(err)
			}
		}
	}
	renamed := func(old, current string, validator bson.M, indexes []mongo.IndexModel) {
		command := bson.D{{Key: "renameCollection", Value: db.Name() + "." + old}, {Key: "to", Value: db.Name() + "." + current}}
		if err := store.client.Database("admin").RunCommand(ctx, command).Err(); err != nil {
			t.Fatal(err)
		}
		if err := db.RunCommand(ctx, bson.D{{Key: "collMod", Value: current}, {Key: "validator", Value: validator}}).Err(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Collection(current).Indexes().CreateMany(ctx, indexes); err != nil {
			t.Fatal(err)
		}
	}
	unvalidated(ConversationEventsCollection)
	rewrite(ConversationEventsCollection, func(event bson.M) {
		event["pair_id"], event["expires_at"] = event["conversation_id"], expiry
		delete(event, "conversation_id")
	})
	renamed(ConversationEventsCollection, legacyEventsCollection, legacyEventValidator(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "pair_id", Value: 1}, {Key: "seq", Value: 1}}, Options: options.Index().SetName("pair_seq_unique").SetUnique(true)},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
	})
	unvalidated(ConversationsCollection)
	rewrite(ConversationsCollection, func(state bson.M) {
		if outbox, ok := state["outbox"].(bson.A); ok {
			for index, item := range outbox {
				event := document(item)
				event["pair_id"] = event["conversation_id"]
				delete(event, "conversation_id")
				outbox[index] = event
			}
		}
		if participants, ok := state["agents"].(bson.A); ok {
			for index, item := range participants {
				participant := document(item)
				for _, field := range []string{"pending_links", "pending_start"} {
					delete(participant, field)
				}
				participants[index] = participant
			}
		}
	})
	renamed(ConversationsCollection, legacyConversationsCollection, conversationValidator(), []mongo.IndexModel{
		{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("owner_idempotency_unique").SetUnique(true)},
		{Keys: bson.D{{Key: "status", Value: 1}}, Options: options.Index().SetName("pair_status")},
	})
	unvalidated(ConversationMessagesCollection)
	if _, err := db.Collection(ConversationMessagesCollection).DeleteOne(ctx, bson.M{"_id": storageMarkerID}); err != nil {
		t.Fatal(err)
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "collMod", Value: ConversationMessagesCollection}, {Key: "validator", Value: legacyMessageValidator()}}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := db.Collection(ConversationRetentionCollection).Drop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation", conversationSettingsField: bson.M{"$exists": true}},
		bson.M{"$rename": bson.M{conversationSettingsField: legacySettingsField}}); err != nil {
		t.Fatal(err)
	}
}

// document is a nested document as a map (decoded as bson.D).
func document(value any) bson.M {
	if m, ok := value.(bson.M); ok {
		return m
	}
	m := bson.M{}
	for _, element := range value.(bson.D) {
		m[element.Key] = element.Value
	}
	return m
}

// turns counts a conversation's stored turn starts and completions by role.
func turns(t *testing.T, store *Store, id string) (started, completed map[conversation.Role]int, events []conversation.Event) {
	t.Helper()
	started, completed = map[conversation.Role]int{}, map[conversation.Role]int{}
	after := uint64(0)
	for {
		page, err := store.ConversationEventsAfter(t.Context(), id, after, 200)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			return started, completed, events
		}
		for _, event := range page {
			if event.Type == conversation.EventAgentTurn {
				switch event.Data["phase"] {
				case "started":
					started[event.Role]++
				case "completed":
					completed[event.Role]++
				}
			}
		}
		events, after = append(events, page...), page[len(page)-1].Seq
	}
}

// A conversation of the release before, with a turn running and its other
// participant idle, is carried over at the Manager's start: the running
// turn is read on from the same process to its end, the idle participant
// takes a new message, and the history goes on without a gap or a repeat.
func TestRunningConversationContinuesAfterTheTransfer(t *testing.T) {
	s := newCloseStack(t)
	s.executions.holdText = "a long task"
	claude, _ := agents.Lookup(agents.Claude)
	c, err := s.engine.Create(t.Context(), conversation.CreateRequest{OwnerID: auth.OwnerID, IdempotencyKey: "create-1", ProfileID: "profile", ProfileRevision: 1,
		Primary: conversation.AgentSpec{Kind: agents.Claude, Model: claude.Models[0].ID, Effort: "high"},
		Peer:    &conversation.AgentSpec{Kind: agents.Claude, Model: claude.Models[0].ID, Effort: "medium"}})
	if err != nil {
		t.Fatal(err)
	}
	s.eventually("active", func() bool { return s.stored(c.ID).Status == conversation.StatusActive })
	for role, text := range map[conversation.Role]string{conversation.Primary: "a long task", conversation.Peer: "a short one"} {
		if _, err := s.engine.SendMessage(t.Context(), conversation.SendRequest{OwnerID: auth.OwnerID, ConversationID: c.ID, IdempotencyKey: "m-" + string(role), To: role, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	s.eventually("the primary's turn runs, the peer's ended", func() bool {
		started, completed, _ := turns(t, s.store.Store, c.ID)
		return started[conversation.Primary] == 1 && completed[conversation.Primary] == 0 && completed[conversation.Peer] == 1
	})
	s.stop()
	asEarlierRelease(t, s.store.Store)
	if err := transferAndInitialize(t, s.store.Store); err != nil {
		t.Fatal(err)
	}
	s.start()
	s.executions.releaseHeld()
	s.eventually("the running turn ended", func() bool {
		_, completed, _ := turns(t, s.store.Store, c.ID)
		return completed[conversation.Primary] == 1
	})
	if _, err := s.engine.SendMessage(t.Context(), conversation.SendRequest{OwnerID: auth.OwnerID, ConversationID: c.ID, IdempotencyKey: "again", To: conversation.Peer, Text: "next"}); err != nil {
		t.Fatal(err)
	}
	s.eventually("the idle participant's next turn ended", func() bool {
		_, completed, _ := turns(t, s.store.Store, c.ID)
		return completed[conversation.Peer] == 2
	})
	if got := len(s.executions.order); got != 2 {
		t.Fatalf("%d processes: the carried-over conversation started new ones", got)
	}
	started, completed, events := turns(t, s.store.Store, c.ID)
	if started[conversation.Primary] != 1 || completed[conversation.Primary] != 1 || started[conversation.Peer] != 2 {
		t.Fatalf("turns started %v, completed %v", started, completed)
	}
	for index, event := range events {
		if event.Seq != uint64(index+1) || event.ConversationID != c.ID {
			t.Fatalf("event %d = seq %d of %q: the history has a gap or a repeat", index, event.Seq, event.ConversationID)
		}
	}
	if status := s.stored(c.ID).Status; status != conversation.StatusActive {
		t.Fatalf("status %s", status)
	}
}
