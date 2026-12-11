//go:build integration

package mongodb

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Everything the messenger between sandboxes stores goes through
// the store and back: the sandbox's option; the conversation's result of
// it, its bound requests and its rate per outside source; the origin of an
// inbox entry, of a stored content and of a stored outcome; the option of a
// recent configuration. Documents without the messenger have none of the
// fields, as in documents written before the option existed.
func TestSandboxMessengerDataPersists(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	raw := func(collection, id string) bson.M {
		t.Helper()
		var document bson.M
		if err := store.database.Collection(collection).FindOne(ctx, bson.M{"_id": id}).Decode(&document); err != nil {
			t.Fatal(err)
		}
		return document
	}

	// The sandbox: listed with its option; a later update keeps the field.
	for id, messenger := range map[string]bool{"with": true, "without": false} {
		sandbox := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning,
			SandboxImage: "image", RepositoryID: "42", Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now, Messenger: messenger}
		if _, outcome, err := store.InsertSessionIntentRecord(ctx, sandbox, 0); err != nil || outcome != session.LifecycleApplied {
			t.Fatal(outcome, err)
		}
	}
	if ok, err := store.SetActiveExecutionsProjection(ctx, "with", 1, now); err != nil || !ok {
		t.Fatalf("update = %v %v", ok, err)
	}
	listed, err := store.ListSessions(ctx, "owner")
	if err != nil || len(listed) != 2 {
		t.Fatalf("sandboxes = %+v %v", listed, err)
	}
	for _, sandbox := range listed {
		if sandbox.Messenger != (sandbox.ID == "with") || sandbox.DisplayIdentity == nil || sandbox.NamespaceSlot == nil {
			t.Fatalf("sandbox %s: messenger %v, name %+v", sandbox.ID, sandbox.Messenger, sandbox.DisplayIdentity)
		}
	}
	if _, stored := raw(SessionsCollection, "without")["messenger"]; stored {
		t.Fatal("a sandbox without the option stores the field")
	}

	t.Run("conditional position update preserves legacy encoding", func(t *testing.T) {
		all, project, off := session.MessengerAll, session.MessengerProject, session.MessengerOff
		sandbox, err := store.SessionByID(ctx, "with")
		if err != nil {
			t.Fatal(err)
		}
		revision := sandbox.ViewRevision
		for _, attempt := range []struct {
			owner    string
			from, to session.MessengerMode
			changed  bool
		}{
			{"someone-else", all, project, false},
			{"owner", project, all, false},
			{"owner", all, all, true},
			{"owner", all, project, true},
			{"owner", all, project, false},
			{"owner", project, project, true},
			{"owner", project, all, true},
			// Off is switched on and off live; it has no fence of its own.
			{"owner", project, off, false},
			{"owner", all, off, true},
			{"owner", all, off, false},
			{"owner", off, project, true},
			{"owner", project, off, true},
			{"owner", off, all, true},
		} {
			got, err := store.CompareAndSetSessionMessenger(ctx, attempt.owner, "with", attempt.from, attempt.to, revision, now)
			if err != nil || got != attempt.changed {
				t.Fatalf("compare-and-set %+v = %v, %v", attempt, got, err)
			}
			if attempt.changed {
				if attempt.from == attempt.to {
					wanted := all
					if attempt.from == all {
						wanted = project
					}
					if stale, err := store.CompareAndSetSessionMessenger(ctx, "owner", "with", attempt.from, wanted, revision, now); stale || err != nil {
						t.Fatalf("a delayed switch crossed the recovery fence: %v %v", stale, err)
					}
				}
				revision++
				doc := raw(SessionsCollection, "with")
				if attempt.to == project && (doc["messenger"] != nil || doc["messenger_scope"] != "project") ||
					attempt.to == all && (doc["messenger"] != true || doc["messenger_scope"] != nil) ||
					attempt.to == off && (doc["messenger"] != nil || doc["messenger_scope"] != nil) {
					t.Fatalf("stored fields after switching to %s: %v %v", attempt.to, doc["messenger"], doc["messenger_scope"])
				}
				record, err := store.SessionByID(ctx, "with")
				if err != nil || record.MessengerMode() != attempt.to || record.RepositoryID != "42" || record.RequestFingerprint != strings.Repeat("a", 64) {
					t.Fatalf("sandbox was not updated by fields: %+v %v", record, err)
				}
			}
		}
		if changed, err := store.CompareAndSetSessionMessenger(ctx, "owner", "with", off, off, revision, now); changed || !errors.Is(err, session.ErrInvalidInput) {
			t.Fatalf("off to off = %v %v", changed, err)
		}
	})

	// The conversation.
	origin := conversation.OutsideOrigin{Sandbox: "europa", SessionID: "with", ConversationID: "sender", Agent: "claude"}
	send := conversation.OutsideSend{RequestID: "request", Generation: 2, ExecutionID: "exec", Sequence: 7, MessageID: "sent", From: origin,
		To: conversation.OutsideDestination{Sandbox: "io", SessionID: "other", ConversationID: "recipient"}, Text: "ping", DeadlineAt: now.Add(30 * time.Second)}
	c := conversation.Conversation{ID: "room", OwnerID: "owner", IdempotencyKey: "room", Fingerprint: strings.Repeat("f", 64), SessionID: "with",
		Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now, Messenger: conversation.MessengerOn,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "opus"}, State: conversation.AgentReady}}}
	if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	c.Revision, c.OutsideSends, c.OutsideRate = 2, []conversation.OutsideSend{send}, map[string][]time.Time{"other": {now, now.Add(time.Second)}}
	c.Inbox = []conversation.InboxEntry{{ID: "received", To: conversation.Primary, Outside: &origin, Seq: 1, State: conversation.MessageAccepted, Revision: 1,
		PayloadRef: "outside", Delivery: conversation.DeliverySteer, AcceptedAt: now}}
	if ok, err := store.ReplaceConversation(ctx, c); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	loaded, err := store.ConversationByID(ctx, "room")
	if err != nil || loaded.Messenger != conversation.MessengerOn || !reflect.DeepEqual(loaded.OutsideSends, c.OutsideSends) ||
		!reflect.DeepEqual(loaded.OutsideRate, c.OutsideRate) || len(loaded.Inbox) != 1 || !reflect.DeepEqual(loaded.Inbox[0].Outside, &origin) {
		t.Fatalf("loaded = %+v %v", loaded, err)
	}
	if id, err := store.OpenConversationIDOn(ctx, "owner", "with"); err != nil || id != "room" {
		t.Fatalf("the sandbox's open conversation = %q %v", id, err)
	}
	plain := c
	plain.ID, plain.IdempotencyKey, plain.SessionID, plain.Revision = "plain", "plain", "without", 1
	plain.Messenger, plain.OutsideSends, plain.OutsideRate, plain.Inbox = "", nil, nil, nil
	if inserted, err := store.InsertConversation(ctx, plain); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	document := raw(ConversationsCollection, "plain")
	for _, field := range []string{"messenger", "messenger_scope", "outside_sends", "outside_rate"} {
		if _, stored := document[field]; stored {
			t.Fatalf("a conversation without the messenger stores %s", field)
		}
	}

	messengerFields := func(doc bson.M) bson.M {
		fields := bson.M{}
		for key, value := range doc {
			if strings.HasPrefix(key, "messenger") {
				fields[key] = value
			}
		}
		return fields
	}

	// Narrowing withdraws the old admission using the projection alone.
	c.Revision++
	c.Messenger = ""
	if ok, err := store.ReplaceConversation(ctx, c); err != nil || !ok {
		t.Fatalf("replace narrowing = %v %v", ok, err)
	}
	if read, err := store.ConversationByID(ctx, c.ID); err != nil || read.Messenger != "" || read.MessengerScope != "" {
		t.Fatalf("read narrowing = %+v %v", read, err)
	}
	if fields := messengerFields(raw(ConversationsCollection, c.ID)); len(fields) != 0 {
		t.Fatalf("narrowing stored extra Messenger data: %v", fields)
	}
	c.Revision++
	c.MessengerScope = "project"
	if ok, err := store.ReplaceConversation(ctx, c); err != nil || !ok {
		t.Fatalf("replace project = %v %v", ok, err)
	}
	if read, err := store.ConversationByID(ctx, c.ID); err != nil || read.Messenger != "" || read.MessengerScope != "project" {
		t.Fatalf("read project = %+v %v", read, err)
	}
	if fields := messengerFields(raw(ConversationsCollection, c.ID)); !reflect.DeepEqual(fields, bson.M{"messenger_scope": "project"}) {
		t.Fatalf("project conversation fields = %v", fields)
	}

	// The content and the outcome of a message from another sandbox.
	payload := conversation.MessagePayload{ConversationID: "room", MessageID: "received", Ref: "outside", To: conversation.Primary, Delivery: conversation.DeliverySteer,
		Text: "Сообщение от Claude из песочницы europa:\nping", Outside: &origin, CreatedAt: now}
	if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || inserted {
		t.Fatalf("the same content must not be stored twice: %v %v", inserted, err)
	}
	if read, err := store.MessagePayload(ctx, "room", "received", "outside"); err != nil || read.Text != payload.Text || !reflect.DeepEqual(read.Outside, &origin) {
		t.Fatalf("content = %+v %v", read, err)
	}
	outcome := conversation.Message{ConversationID: "room", ID: "received", To: conversation.Primary, Outside: &origin, State: conversation.MessageDelivered,
		Revision: 1, PayloadRef: "outside", Delivery: conversation.DeliverySteer, AcceptedAt: now}
	if err := store.InsertMessageOutcome(ctx, outcome); err != nil {
		t.Fatal(err)
	}
	if read, err := store.MessageOutcome(ctx, "room", "received"); err != nil || !reflect.DeepEqual(read.Outside, &origin) || read.State != conversation.MessageDelivered {
		t.Fatalf("outcome = %+v %v", read, err)
	}

	// The recent configuration repeats the option.
	for key, messenger := range map[string]bool{"on": true, "off": false, "project": false} {
		entry := recentEntry("owner", key, "conversation-"+key, now)
		entry.Messenger = messenger
		if key == "project" {
			entry.MessengerScope = "project"
		}
		if err := store.RecordConfiguration(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	recent, err := store.RecentConfigurations(ctx, "owner", conversation.RecentConfigurationLimit)
	if err != nil || len(recent) != 3 {
		t.Fatalf("recent = %+v %v", recent, err)
	}
	for _, entry := range recent {
		if entry.Messenger != (entry.ConversationID == "conversation-on") || (entry.MessengerScope == "project") != (entry.ConversationID == "conversation-project") {
			t.Fatalf("recent configuration of %s: messenger %v", entry.ConversationID, entry.Messenger)
		}
	}
}
