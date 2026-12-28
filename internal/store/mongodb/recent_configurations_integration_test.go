//go:build integration

package mongodb

import (
	"fmt"
	"slices"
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
	store, _ := mongoStoreWithCollections(t, RecentConfigurationsCollection, RecentAgentModelsCollection)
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
	// A replaced entry keeps the last choice of questions, also when it is off.
	for i, ask := range []bool{true, false} {
		entry := recentEntry("owner", "b", fmt.Sprint("ask-", i), at.Add(time.Duration(3+i)*time.Second))
		entry.AskQuestions = ask
		record(entry)
		if entries, err := store.RecentConfigurations(ctx, "owner", 5); err != nil || len(entries) != 2 || entries[0].AskQuestions != ask {
			t.Fatalf("after choice %v: %+v, %v", ask, entries, err)
		}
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
	store, _ := mongoStoreWithCollections(t, RecentConfigurationsCollection, RecentAgentModelsCollection)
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

// Regression: a prune that selected an entry as past the newest
// five must not delete it once a newer success refreshed it meanwhile.
func TestRecentConfigurationsPruneKeepsAnEntryRefreshedAfterSelection(t *testing.T) {
	store, _ := mongoStoreWithCollections(t, RecentConfigurationsCollection, RecentAgentModelsCollection)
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
