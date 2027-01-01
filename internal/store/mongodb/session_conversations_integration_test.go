//go:build integration

package mongodb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestSessionConversationsBatchProjectsLatestOwnerConversation(t *testing.T) {
	store := pairMongoStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	seedProviderSandbox(t, store, "pair", now)
	seedProviderSandbox(t, store, "solo", now)
	seedProviderSandbox(t, store, "empty", now)
	seedProviderSandbox(t, store, "api", now)
	seedProviderSandbox(t, store, "conflict", now)
	create := func(id, session, owner, reason string, offset time.Duration, paired bool) {
		t.Helper()
		participants := []conversation.Participant{{Role: conversation.Primary}}
		if paired {
			participants = append(participants, conversation.Participant{Role: conversation.Peer})
		}
		value := conversation.Conversation{
			ID: id, SessionID: session, OwnerID: owner, IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64),
			Status: conversation.StatusStopped, StatusReason: reason, Participants: participants, Revision: 1,
			CreatedAt: now.Add(offset), UpdatedAt: now.Add(offset), ActivityAt: now.Add(2 * offset),
		}
		if id == "active-pair" || id == "old-solo" || id == "foreign-api" {
			value.Configuration = &conversation.Configuration{AskQuestions: true}
		}
		if reason == "not_admitted" {
			value.Status = conversation.StatusFailed
		}
		if id == "plain-api" || id == "ordinary" {
			value.Status, value.OpenSession = conversation.StatusActive, session
			value.ServiceControlled = id == "plain-api"
		}
		if ok, err := store.InsertConversation(t.Context(), value); err != nil || !ok {
			t.Fatalf("insert %s: %v %v", id, ok, err)
		}
	}
	create("old-solo", "pair", "owner", "", time.Second, false)
	create("active-pair", "pair", "owner", "", 2*time.Second, true)
	create("foreign", "pair", "other", "", 3*time.Second, false)
	create("sealed-key", "pair", "owner", "not_admitted", 4*time.Second, false)
	create("current-solo", "solo", "owner", "", 3*time.Second, false)
	create("plain-api", "api", "owner", "", time.Second, false)
	create("foreign-api", "api", "other", "", 2*time.Second, false)
	create("ambiguous", "conflict", "owner", "", time.Second, false)
	create("belongs-to-other", "empty", "other", "", time.Second, true)
	create("without-owner-sandbox", "unknown", "owner", "", time.Second, true)

	ids := []string{"pair", "empty", "unknown"}
	for i := range 125 {
		ids = append(ids, fmt.Sprintf("absent-%d", i))
	}
	ids = append(ids, "solo", "api", "conflict") // next bounded batch
	links := chatintegrations.ConversationLinks{
		Mattermost: map[string]bool{"old-solo": true, "foreign-api": true, "ambiguous": true},
		Telegram:   map[string]bool{"current-solo": true, "sealed-key": true, "ambiguous": true},
	}
	got, err := store.SessionConversations(t.Context(), "owner", ids, links)
	if err != nil || len(got) != 4 || got["pair"].Mode != "pair" || !got["pair"].ActivityAt.Equal(now.Add(4*time.Second)) ||
		got["solo"].Mode != "solo" || !got["solo"].ActivityAt.Equal(now.Add(6*time.Second)) ||
		got["pair"].Integration != chatintegrations.IntegrationMattermost || got["solo"].Integration != chatintegrations.IntegrationTelegram ||
		got["api"].Integration != chatintegrations.IntegrationAPI || got["conflict"].Integration != chatintegrations.IntegrationUnknown {
		t.Fatalf("metadata = %+v, err = %v", got, err)
	}
	if !got["pair"].AsksQuestions || got["solo"].AsksQuestions || got["api"].AsksQuestions {
		t.Fatalf("rooms with questions = %+v", got)
	}
	if !got["api"].ServiceControlled || got["solo"].ServiceControlled || got["pair"].ServiceControlled {
		t.Fatalf("service control = %+v", got)
	}
	foreign, err := store.SessionConversations(t.Context(), "other", ids, links)
	if err != nil || len(foreign) != 0 {
		t.Fatalf("foreign metadata = %+v, err = %v", foreign, err)
	}
	links.Unavailable = true
	got, err = store.SessionConversations(t.Context(), "owner", []string{"pair", "api"}, links)
	if err != nil || got["pair"].Integration != chatintegrations.IntegrationMattermost || got["api"].Integration != chatintegrations.IntegrationUnknown {
		t.Fatalf("metadata during a link read failure = %+v, err = %v", got, err)
	}

	// The latest conversation still carries the flag after it ends.
	ended, err := store.ConversationByID(t.Context(), "plain-api")
	if err != nil {
		t.Fatal(err)
	}
	ended.Status, ended.OpenSession = conversation.StatusStopped, ""
	ended.Revision++
	if ok, err := store.ReplaceConversation(t.Context(), ended); err != nil || !ok {
		t.Fatalf("stop controlled conversation: %v %v", ok, err)
	}
	got, err = store.SessionConversations(t.Context(), "owner", []string{"api"}, links)
	if err != nil || got["api"].Mode != "solo" || !got["api"].ServiceControlled || got["api"].Work != nil {
		t.Fatalf("ended conversation = %+v, err = %v", got, err)
	}
	create("ordinary", "api", "owner", "", 3*time.Second, false)
	got, err = store.SessionConversations(t.Context(), "owner", []string{"api"}, links)
	if err != nil || got["api"].ServiceControlled || got["api"].Work == nil {
		t.Fatalf("new ordinary conversation = %+v, err = %v", got, err)
	}

	// The summary read from the projection is the one the runner compares:
	// a Codex command that outlived its turn, then a turn beside it.
	ordinary, err := store.ConversationByID(t.Context(), "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	ordinary.Participants[0].Spec, ordinary.Participants[0].State = conversation.AgentSpec{Kind: "codex"}, conversation.AgentReady
	ordinary.Participants[0].ActiveTools = []conversation.ActiveTool{{ID: "c9", TurnID: "ended", Name: "shell", Input: "npm run dev"}}
	for _, turn := range []string{"", "turn-B"} {
		ordinary.Participants[0].TurnID = turn
		ordinary.Revision++
		if ok, err := store.ReplaceConversation(t.Context(), ordinary); err != nil || !ok {
			t.Fatalf("save the command: %v %v", ok, err)
		}
		got, err = store.SessionConversations(t.Context(), "owner", []string{"api"}, links)
		if work := got["api"].Work; err != nil || work == nil || *work != ordinary.WorkSummary() || work.BackgroundOnly != (turn == "") {
			t.Fatalf("turn %q: work = %+v, err = %v", turn, got["api"].Work, err)
		}
	}
}
