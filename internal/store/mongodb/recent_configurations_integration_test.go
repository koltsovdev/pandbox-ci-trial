//go:build integration

package mongodb

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func recentEntry(owner, key, conversationID string, at time.Time) conversation.RecentConfiguration {
	return conversation.RecentConfiguration{OwnerID: owner, Key: key, ConversationID: conversationID, SucceededAt: at, Configuration: conversation.Configuration{
		ProfileID: "profile-" + key, ProfileRevision: 2, ReleaseID: "release", AgentFullAccess: true, RepositoryID: "42",
		Participants: []conversation.ConfiguredParticipant{
			{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high", ServiceTier: "fast"}},
			{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "medium"}},
		}}}
}

func recentIDs(t *testing.T, store *Store, owner string) []string {
	t.Helper()
	entries, err := store.RecentConfigurations(t.Context(), owner, conversation.RecentConfigurationLimit)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.ConversationID)
	}
	return ids
}

// One entry per owner and configuration, from its latest
// success; a repeated or older write changes nothing; the newest five stay.
func TestRecentConfigurationsStoreOrderDedupAndLimit(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	record := func(e conversation.RecentConfiguration) {
		t.Helper()
		if err := store.RecordConfiguration(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	record(recentEntry("owner", "a", "c1", at))
	record(recentEntry("owner", "b", "c2", at.Add(time.Second)))
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"c2", "c1"}) {
		t.Fatalf("order = %v", got)
	}
	// The same configuration's newer success moves its one entry up.
	record(recentEntry("owner", "a", "c3", at.Add(2*time.Second)))
	// Repeats and older successes of it never move it back.
	record(recentEntry("owner", "a", "c3", at.Add(2*time.Second)))
	record(recentEntry("owner", "a", "c1", at))
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"c3", "c2"}) {
		t.Fatalf("after a newer success = %v", got)
	}
	// The same millisecond: the conversation ID decides, for the entry and the order.
	record(recentEntry("owner", "b", "c9", at.Add(2*time.Second)))
	record(recentEntry("owner", "b", "c4", at.Add(2*time.Second)))
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"c9", "c3"}) {
		t.Fatalf("tie-break = %v", got)
	}
	entries, err := store.RecentConfigurations(ctx, "owner", 5)
	if want := recentEntry("owner", "b", "c9", at.Add(2*time.Second)); err != nil || !entries[0].SucceededAt.Equal(want.SucceededAt) ||
		entries[0].ProfileID != "profile-b" || entries[0].ProfileRevision != 2 || entries[0].ReleaseID != "release" || !entries[0].AgentFullAccess ||
		entries[0].RepositoryID != "42" || !slices.Equal(entries[0].Participants, want.Participants) || entries[0].OwnerID != "owner" {
		t.Fatalf("entry = %+v %v", entries, err)
	}
	// Seven configurations: the newest five are listed and kept.
	for i := range 7 {
		record(recentEntry("owner", fmt.Sprint("n", i), fmt.Sprint("n", i), at.Add(time.Duration(10+i)*time.Second)))
	}
	record(recentEntry("other", "a", "x1", at))
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"n6", "n5", "n4", "n3", "n2"}) {
		t.Fatalf("newest five = %v", got)
	}
	if n, err := store.database.Collection(RecentConfigurationsCollection).CountDocuments(ctx, bson.M{"owner_id": "owner"}); err != nil || n != 5 {
		t.Fatalf("kept for the owner = %d %v", n, err)
	}
	if got := recentIDs(t, store, "other"); !slices.Equal(got, []string{"x1"}) {
		t.Fatalf("another owner's list = %v", got)
	}
}

func TestRecentAgentModelsKeepDistinctModelsPerProvider(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := store.RecordConfiguration(ctx, recentEntry("owner", "pair", "conversation", at)); err != nil {
		t.Fatal(err)
	}
	record := func(kind, model, effort, id string, seconds int) {
		t.Helper()
		err := store.RecordRecentAgentModel(ctx, "owner", session.RecentAgentModel{
			AgentSelection: session.AgentSelection{Kind: kind, Model: model, Effort: effort},
			SucceededAt:    at.Add(time.Duration(seconds) * time.Second), SourceID: id,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range recentAgentModelLimit + 2 {
		record("codex", fmt.Sprintf("gpt-%02d", i), "medium", fmt.Sprint("terminal-", i), i+1)
	}
	record("claude", "sonnet", "low", "terminal-claude", 15)
	record("claude", "haiku", "medium", "terminal-haiku", 14)
	record("claude", "sonnet", "high", "terminal-claude-old", 13)
	models, err := store.RecentAgentModels(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	var codex, claude []string
	for _, model := range models {
		if model.Kind == "codex" {
			codex = append(codex, model.Model)
		} else {
			claude = append(claude, model.Model+":"+model.Effort)
		}
	}
	if len(codex) != recentAgentModelLimit || !slices.Equal(codex[:3], []string{"gpt-13", "gpt-12", "gpt-11"}) ||
		!slices.Equal(claude, []string{"sonnet:low", "haiku:medium", "opus:medium"}) {
		t.Fatalf("Codex %v, Claude %v", codex, claude)
	}
	if other, err := store.RecentAgentModels(ctx, "other"); err != nil || len(other) != 0 {
		t.Fatalf("other account models: %+v, %v", other, err)
	}
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"conversation"}) {
		t.Fatalf("configuration recents = %v", got)
	}
	rollback := &IncompatibleStorageError{Collections: map[string]int64{}, SampleIDs: map[string][]string{}}
	if err := store.checkDocuments(ctx, RecentConfigurationsCollection, recentConfigurationValidator(), rollback); err != nil || len(rollback.Collections) != 0 {
		t.Fatalf("the previous quick-start validator rejected data after model history writes: %v, %v", rollback, err)
	}
}

// A stored success that is not recorded
// is recovered also once its conversation ended; the entry outlives the
// conversation document and its events; the previous release's whole
// document save drops the conversation's fields and leaves the entry.
func TestRecentConfigurationsDurabilityAndRollback(t *testing.T) {
	store := pairMongoStore(t)
	ctx, sessions := t.Context(), store.database.Collection(ConversationsCollection)
	now := time.Now().UTC().Truncate(time.Millisecond)
	entry := recentEntry("owner", "a", "owed", now)
	p := conversation.Conversation{ID: "owed", OwnerID: "owner", IdempotencyKey: "key", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox",
		Status: conversation.StatusStopped, StatusReason: "user_stopped", Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
		Participants:  []conversation.Participant{{Role: conversation.Primary, Spec: entry.Participants[0].Agent, State: conversation.AgentStopped}},
		Configuration: &entry.Configuration, SucceededAt: &now}
	if inserted, err := store.InsertConversation(ctx, p); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	loaded, err := store.ConversationByID(ctx, "owed")
	if err != nil || loaded.Configuration == nil || !slices.Equal(loaded.Configuration.Participants, entry.Participants) || loaded.Configuration.ReleaseID != "release" ||
		loaded.SucceededAt == nil || !loaded.SucceededAt.Equal(now) || loaded.ConfigurationRecorded {
		t.Fatalf("loaded = %+v %v", loaded, err)
	}
	open, err := store.ListOpenConversations(ctx)
	if err != nil || len(open) != 1 || open[0].ID != "owed" || open[0].Settled() {
		t.Fatalf("an ended conversation that owes its success is not recovered: %+v %v", open, err)
	}
	if err := store.RecordConfiguration(ctx, recentEntry("owner", "a", "owed", now)); err != nil {
		t.Fatal(err)
	}
	loaded.Revision, loaded.ConfigurationRecorded = 2, true
	if ok, err := store.ReplaceConversation(ctx, loaded); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	if open, err := store.ListOpenConversations(ctx); err != nil || len(open) != 0 {
		t.Fatalf("a recorded success keeps its conversation open: %+v %v", open, err)
	}

	// Rollback: the previous release reads the document into a type
	// without the three fields and replaces it whole.
	var raw bson.D
	if err := sessions.FindOne(ctx, bson.M{"_id": "owed"}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	previous := slices.DeleteFunc(slices.Clone(raw), func(e bson.E) bool {
		return e.Key == "configuration" || e.Key == "succeeded_at" || e.Key == "configuration_recorded"
	})
	if len(previous) != len(raw)-3 {
		t.Fatalf("the stored document lacks a field: %v", raw)
	}
	if _, err := sessions.ReplaceOne(ctx, bson.M{"_id": "owed"}, previous); err != nil {
		t.Fatal(err)
	}
	back, err := store.ConversationByID(ctx, "owed")
	if err != nil || back.Configuration != nil || back.SucceededAt != nil || back.ConfigurationRecorded || !back.Settled() {
		t.Fatalf("returned = %+v %v", back, err)
	}
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"owed"}) {
		t.Fatalf("after the rollback save = %v", got)
	}

	// The conversation, its events and their expiry are gone: the entry stays.
	if err := store.InsertConversationEvent(ctx, conversation.Event{ConversationID: "owed", Seq: 1, Type: conversation.EventConversationStatus, At: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.Collection(ConversationEventsCollection).DeleteMany(ctx, bson.M{"conversation_id": "owed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.DeleteOne(ctx, bson.M{"_id": "owed"}); err != nil {
		t.Fatal(err)
	}
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"owed"}) {
		t.Fatalf("after its conversation is gone = %v", got)
	}
}

// First writes of one configuration
// that race (no entry yet) keep the newest success, whichever insert wins.
func TestRecentConfigurationsConcurrentFirstWritesKeepTheNewest(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	for round := range 30 {
		key := fmt.Sprint("race", round)
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- store.RecordConfiguration(ctx, recentEntry(fmt.Sprint("owner", round), key, fmt.Sprint("c", i), at.Add(time.Duration(i)*time.Millisecond)))
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if got := recentIDs(t, store, fmt.Sprint("owner", round)); !slices.Equal(got, []string{"c7"}) {
			t.Fatalf("round %d: racing first writes kept %v, want the newest c7", round, got)
		}
	}
}

// Regression: a prune that selected an entry as past the newest
// five must not delete it once a newer success refreshed it meanwhile.
func TestRecentConfigurationsPruneKeepsAnEntryRefreshedAfterSelection(t *testing.T) {
	store := pairMongoStore(t)
	ctx, collection := t.Context(), store.database.Collection(RecentConfigurationsCollection)
	at := time.Now().UTC().Truncate(time.Millisecond)
	for i, key := range []string{"a", "b", "c", "d", "e", "f"} {
		e := recentEntry("owner", key, key, at.Add(time.Duration(i)*time.Second))
		if _, err := collection.InsertOne(ctx, recentConfigurationDocument{ID: "owner/" + key, OwnerID: "owner", Configuration: e.Configuration,
			SucceededAt: e.SucceededAt, ConversationID: e.ConversationID}); err != nil {
			t.Fatal(err)
		}
	}
	// f's prune selects a, then pauses before its delete.
	older, err := store.olderRecentConfigurations(ctx, "owner")
	if err != nil || len(older) != 1 || older[0].ID != "owner/a" {
		t.Fatalf("selected = %+v %v", older, err)
	}
	// Meanwhile a succeeds again: it moves to the top, and its prune removes b.
	if err := store.RecordConfiguration(ctx, recentEntry("owner", "a", "a-new", at.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	store.deleteUnchangedRecentConfigurations(ctx, older)
	if got := recentIDs(t, store, "owner"); !slices.Equal(got, []string{"a-new", "f", "e", "d", "c"}) {
		t.Fatalf("after the paused prune = %v", got)
	}
}
