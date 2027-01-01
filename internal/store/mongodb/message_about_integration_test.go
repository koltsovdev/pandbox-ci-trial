//go:build integration

package mongodb

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
)

// What a message says about its card comes back from every document that
// holds it: the stored message a repeat admits, the outbox, and the published
// event as the history and the feed read it.
func TestFieldsOfAMessageAreStored(t *testing.T) {
	store := readyFeedStore(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	card := conversation.MessageCard{Kind: "merge_request", Text: "Retry once", Host: "gitlab", Reference: 12, URL: "https://gitlab.example/12"}
	for index, about := range []*conversation.MessageAbout{
		{Card: card, Decision: &conversation.MessageDecision{Type: "merge", Comment: "Thanks!", TargetBranch: "main", SourceBranch: "delete"}},
		{Card: card, Update: &conversation.MessageUpdate{Type: "failed", Status: "failed", FailedJobs: []string{"unit", "lint"}, FailedJobsCount: 9, OptionalFailedCount: 1, FailedJobsMore: true}},
		nil, // a message stored before
	} {
		room := "about-" + string(rune('a'+index))
		payload := conversation.MessagePayload{ConversationID: room, MessageID: "m", Ref: "r", To: conversation.Primary, Delivery: conversation.DeliverySteer,
			Text: "text", IdempotencyKey: "key", Fingerprint: strings.Repeat("a", 64), Question: 1, About: about, CreatedAt: at}
		if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
			t.Fatalf("insert message = %t, %v", inserted, err)
		}
		if command, err := store.CommandByKey(ctx, room, "key"); err != nil || command.Payload == nil || !reflect.DeepEqual(command.Payload.About, about) {
			t.Fatalf("message of the key = %+v, %v", command.Payload, err)
		}

		event := conversation.Event{ConversationID: room, Seq: 1, Type: conversation.EventUserInput, Role: conversation.Primary, At: at, Full: true, About: about,
			Data: map[string]any{"message_id": "m", "to": "primary", "text": "text", "question_id": int64(1)}}
		record := conversation.Conversation{ID: room, OwnerID: "owner", IdempotencyKey: room, Fingerprint: strings.Repeat("b", 64), SessionID: room,
			Status: conversation.StatusStopped, Revision: 1, EventSeq: 1, EventsOrder: "state_first", Outbox: []conversation.Event{event},
			CreatedAt: at, UpdatedAt: at, ActivityAt: at,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}, State: conversation.AgentReady}}}
		if inserted, err := store.InsertConversation(ctx, record); err != nil || !inserted {
			t.Fatalf("insert conversation = %t, %v", inserted, err)
		}
		loaded, err := store.ConversationByID(ctx, room)
		if err != nil || len(loaded.Outbox) != 1 || !reflect.DeepEqual(loaded.Outbox[0].About, about) {
			t.Fatalf("outbox = %+v, %v", loaded.Outbox, err)
		}
		if err := store.InsertConversationEvent(ctx, loaded.Outbox[0]); err != nil {
			t.Fatal(err)
		}
		window, err := store.ConversationHistoryWindow(ctx, room, conversation.HistoryQuery{Limit: 1, ContextLimit: 1})
		if err != nil || len(window.Events) != 1 || !reflect.DeepEqual(window.Events[0].About, about) {
			t.Fatalf("history = %+v, %v", window.Events, err)
		}
		seen, err := store.FeedMessageEvent(ctx, mobilefeed.NewBudget(1<<20), room, "m", []string{conversation.EventUserInput}, 0, 1, false)
		if err != nil || seen == nil || !reflect.DeepEqual(seen.About, about) {
			t.Fatalf("feed = %+v, %v", seen, err)
		}
	}
}
