//go:build integration

package mongodb

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPairSessionsAndEventsPersist(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	p := conversation.Conversation{ID: "pair-1", OwnerID: "owner", IdempotencyKey: "key", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox",
		Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now}
	p.Participants = []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "high"}, State: conversation.AgentReady, Generation: 1, ExecutionID: "e1", ProcessKey: strings.Repeat("a", 32), Cursor: 7},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "medium"}, State: conversation.AgentIdle, ConversationID: "thread"},
	}
	p.Pending = []conversation.Pending{{ID: "m1", To: conversation.Peer, FromPeer: true, AcceptedAt: now}}
	p.Participants[0].Notices = []conversation.OpenNotice{{ID: "n1", Reason: "partner_unavailable", Text: "[Pandbox system notice]\nGo on.", SentTo: 1, Retries: 2}}
	if inserted, err := store.InsertConversation(ctx, p); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	duplicate := p
	duplicate.ID = "pair-2"
	if inserted, err := store.InsertConversation(ctx, duplicate); err != nil || inserted {
		t.Fatalf("idempotency key must be unique per owner: %v %v", inserted, err)
	}
	loaded, err := store.ConversationByIdempotencyKey(ctx, "owner", "key")
	if err != nil || loaded.ID != "pair-1" || loaded.Participants[0].ProcessKey != p.Participants[0].ProcessKey || loaded.Participants[0].Cursor != 7 || len(loaded.Pending) != 1 ||
		len(loaded.Participants[0].Notices) != 1 || loaded.Participants[0].Notices[0] != p.Participants[0].Notices[0] {
		t.Fatalf("loaded = %+v %v", loaded, err)
	}
	stale := loaded
	loaded.Revision = 2
	loaded.StatusReason = "replaced"
	if ok, err := store.ReplaceConversation(ctx, loaded); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	stale.Revision = 2
	if ok, err := store.ReplaceConversation(ctx, stale); err != nil || ok {
		t.Fatalf("a stale revision must not overwrite: %v %v", ok, err)
	}
	open, err := store.ListOpenConversations(ctx)
	if err != nil || len(open) != 1 || open[0].StatusReason != "replaced" {
		t.Fatalf("open = %+v %v", open, err)
	}
	for seq := uint64(1); seq <= 3; seq++ {
		if err := store.InsertConversationEvent(ctx, conversation.Event{ConversationID: "pair-1", Seq: seq, Type: conversation.EventMessage, Role: conversation.Primary, At: now, Data: map[string]any{"text": "Сообщение", "n": int(seq)}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertConversationEvent(ctx, conversation.Event{ConversationID: "pair-1", Seq: 2, Type: "dup", At: now}); err == nil {
		t.Fatal("event sequence must be unique per pair")
	}
	events, err := store.ConversationEventsAfter(ctx, "pair-1", 1, 10)
	if err != nil || len(events) != 2 || events[0].Seq != 2 || events[1].Data["text"] != "Сообщение" {
		t.Fatalf("events = %+v %v", events, err)
	}
	if _, err := store.ConversationByID(ctx, "missing"); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}

}

// pairMongoStore owns one isolated, initialized database with an
// installation document, for a pair scenario; it is dropped when the test ends.
func pairMongoStore(t *testing.T) *Store {
	t.Helper()
	store, _ := providerMongoStore(t)
	if _, err := store.InstallationID(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store
}

// A conversation saved by an older release as paused at its message
// limit still loads. Recovery sees LegacyPaused and the next write drops
// the retired fields.
func TestPausedPairDocumentFromBeforeTheMessageLimitRemovalLoads(t *testing.T) {
	store := pairMongoStore(t)
	ctx, sessions := t.Context(), store.database.Collection(ConversationsCollection)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := sessions.InsertOne(ctx, bson.M{"_id": "paused-pair", "owner_id": "owner", "idempotency_key": "old", "fingerprint": strings.Repeat("f", 64), "session_id": "sandbox",
		"status": "active", "paused": true, "pause_reason": "message_limit", "task_messages": 30, "revision": 4, "event_seq": 9,
		"agents":     bson.A{bson.M{"role": "primary", "state": "ready"}, bson.M{"role": "peer", "state": "ready"}},
		"created_at": now, "updated_at": now, "activity_at": now}); err != nil {
		t.Fatal(err)
	}
	open, err := store.ListOpenConversations(ctx)
	if err != nil || len(open) != 1 || !open[0].LegacyPaused || open[0].Revision != 4 {
		t.Fatalf("open = %+v %v", open, err)
	}
	resumed := open[0]
	resumed.LegacyPaused, resumed.Revision = false, 5
	if ok, err := store.ReplaceConversation(ctx, resumed); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	var raw bson.M
	if err := sessions.FindOne(ctx, bson.M{"_id": "paused-pair"}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"paused", "pause_reason", "task_messages"} {
		if _, kept := raw[field]; kept {
			t.Fatalf("%s survived the write: %v", field, raw)
		}
	}
}

// A conversation with one participant is stored and loads with
// exactly one; the validator still refuses none or three. A
// participant in a handshake retry keeps its reason, phase, spent restarts
// and the retry's Ending with its phase and request, and the wait of a start.
func TestConversationWithOneParticipantPersists(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	retry := conversation.Ending{Generation: 2, ExecutionID: "exec-2", Action: "restart", Reason: "handshake_timeout", At: now, Phase: "thread_resume", Request: 4, Retry: true}
	c := conversation.Conversation{ID: "solo", OwnerID: "owner", IdempotencyKey: "solo", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox",
		Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high", ServiceTier: "fast"},
			State: conversation.AgentRestarting, StateReason: "handshake_timeout", StatePhase: "thread_resume", Generation: 2, Restarts: []time.Time{now}, Ending: &retry,
			Wait: &conversation.StartWait{Cause: "sandbox_not_ready", Since: now}}}}
	if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	loaded, err := store.ConversationByID(ctx, "solo")
	if err != nil || len(loaded.Participants) != 1 || loaded.Paired() || loaded.Participants[0].Spec.ServiceTier != "fast" || loaded.Participant(conversation.Peer) != nil {
		t.Fatalf("loaded = %+v %v", loaded, err)
	}
	if a := loaded.Participants[0]; a.StatePhase != "thread_resume" || a.StateReason != "handshake_timeout" || len(a.Restarts) != 1 || a.Ending == nil || *a.Ending != retry {
		t.Fatalf("retry state = %s/%s/%s, restarts %v, ending %+v", a.State, a.StateReason, a.StatePhase, a.Restarts, a.Ending)
	}
	if wait := loaded.Participants[0].Wait; wait == nil || wait.Cause != "sandbox_not_ready" || !wait.Since.Equal(now) {
		t.Fatalf("wait = %+v", wait)
	}
	t.Run("turn data", func(t *testing.T) { conversationTurnDataPersists(t, store) })
	for _, participants := range [][]conversation.Participant{{}, {c.Participants[0], c.Participants[0], c.Participants[0]}} {
		invalid := c
		invalid.ID, invalid.IdempotencyKey, invalid.Participants = "invalid", "invalid", participants
		if _, err := store.InsertConversation(ctx, invalid); err == nil {
			t.Fatalf("%d participants must be refused", len(participants))
		}
	}
}

// A conversation is stored before its events, with the events
// it reflects that are not stored yet (its outbox), the write's SaveID and
// a cursor inside an output chunk. An ended conversation with an outbox is
// still listed for recovery; one with an empty outbox is not.
func TestConversationOutboxAndSaveIDPersist(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	c := conversation.Conversation{ID: "ended", OwnerID: "owner", IdempotencyKey: "ended", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox",
		Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now, EventSeq: 3,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}, State: conversation.AgentReady, Cursor: 7, CursorSkip: 120}}}
	if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	c.Revision, c.Status, c.SaveID, c.EventsOrder = 2, conversation.StatusStopped, "save-2", "state_first"
	c.Outbox = []conversation.Event{{ConversationID: "ended", Seq: 3, Type: conversation.EventConversationStatus, At: now, Data: map[string]any{"status": "stopped"}}}
	if ok, err := store.ReplaceConversation(ctx, c); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	loaded, err := store.ConversationByID(ctx, "ended")
	if err != nil || loaded.SaveID != "save-2" || loaded.EventsOrder != "state_first" || len(loaded.Outbox) != 1 || loaded.Outbox[0].Seq != 3 ||
		loaded.Outbox[0].Data["status"] != "stopped" || loaded.Participants[0].Cursor != 7 || loaded.Participants[0].CursorSkip != 120 {
		t.Fatalf("loaded = %+v %v", loaded, err)
	}
	listed := func() bool {
		open, err := store.ListOpenConversations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(open, func(p conversation.Conversation) bool { return p.ID == "ended" })
	}
	if !listed() {
		t.Fatal("an ended conversation with unstored events must be listed for recovery")
	}
	c.Revision, c.SaveID, c.Outbox = 3, "save-3", nil
	if ok, err := store.ReplaceConversation(ctx, c); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	if listed() {
		t.Fatal("an ended conversation with an empty outbox is not open")
	}
}

// Manager initialization preserves retired settings so an older release
// can still read the original document on rollback.
func TestRetiredPairSettingsSurviveInitialization(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	owners := bson.D{
		{Key: pairSettingsKey("old"), Value: bson.D{{Key: "revision", Value: int64(4)}, {Key: "idle_minutes", Value: 45}}},
		{Key: pairSettingsKey("current"), Value: bson.D{{Key: "revision", Value: int64(2)}, {Key: "idle_seconds", Value: 0}}},
	}
	installations := store.database.Collection(InstallationsCollection)
	if _, err := installations.UpdateOne(ctx, bson.M{"_id": "installation"}, bson.M{"$set": bson.M{conversationSettingsField: owners}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	var raw bson.Raw
	if err := installations.FindOne(ctx, bson.M{"_id": "installation"}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	want, err := bson.Marshal(owners)
	if err != nil || !bytes.Equal(raw.Lookup(conversationSettingsField).Value, want) {
		t.Fatalf("initialization changed retired settings: %v", err)
	}
}

func seedRetiredPairSettings(t *testing.T, store *Store, owner string, seconds int) bson.D {
	t.Helper()
	settings := bson.D{{Key: "revision", Value: int64(1)}, {Key: "idle_seconds", Value: seconds},
		{Key: "max_message_chars", Value: 20_000}, {Key: "queue_limit", Value: 10}, {Key: "messages_per_minute", Value: 10}}
	path := conversationSettingsField + "." + pairSettingsKey(owner)
	if _, err := store.database.Collection(InstallationsCollection).UpdateOne(t.Context(), bson.M{"_id": "installation"}, bson.M{"$set": bson.M{path: settings}}); err != nil {
		t.Fatal(err)
	}
	return settings
}

func assertRetiredPairSettings(t *testing.T, store *Store, owner string, settings bson.D) {
	t.Helper()
	var raw bson.Raw
	if err := store.database.Collection(InstallationsCollection).FindOne(t.Context(), bson.M{"_id": "installation"}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	want, err := bson.Marshal(settings)
	got, ok := raw.Lookup(conversationSettingsField, pairSettingsKey(owner)).DocumentOK()
	if err != nil || !ok || !bytes.Equal(got, want) {
		t.Fatalf("stored settings changed: %v", err)
	}
}

// Message payloads are immutable per reference, one per key and
// conversation; outcomes are stored once; an ended conversation's messages
// get its expiry; an ended conversation with outcomes or an expiry not
// stored is still run by a Manager.
func TestConversationMessagesPersist(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	payload := conversation.MessagePayload{ConversationID: "c1", MessageID: "m1", Ref: "r1", To: conversation.Primary, Delivery: conversation.DeliverySteer,
		Text: "Посмотри тест", IdempotencyKey: "post-1", Fingerprint: strings.Repeat("a", 64), CreatedAt: now}
	if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || inserted {
		t.Fatalf("the same reference must not be stored twice: %v %v", inserted, err)
	}
	other := payload
	other.MessageID, other.Ref = "m2", "r2"
	if inserted, err := store.InsertMessagePayload(ctx, other); err != nil || inserted {
		t.Fatalf("a key names one message per conversation: %v %v", inserted, err)
	}
	other.ConversationID = "c2"
	if inserted, err := store.InsertMessagePayload(ctx, other); err != nil || !inserted {
		t.Fatalf("keys are per conversation: %v %v", inserted, err)
	}
	// Payloads without a key (edits, partner messages, older data) never collide on it.
	for _, ref := range []string{"r3", "r4"} {
		edit := conversation.MessagePayload{ConversationID: "c1", MessageID: "m1", Ref: ref, To: conversation.Primary, Text: ref, CreatedAt: now}
		if inserted, err := store.InsertMessagePayload(ctx, edit); err != nil || !inserted {
			t.Fatalf("keyless %s = %v %v", ref, inserted, err)
		}
	}
	// A payload with attachments keeps the composed text and its
	// files, in order with repeats, through the store; one without has none.
	files := []conversation.FileAttachment{{File: "screen.png", Path: "/workspace/attachments/screen.png"}, {File: "имя.txt", Path: "/workspace/attachments/имя.txt"},
		{File: "screen.png", Path: "/workspace/attachments/screen.png"}}
	withFiles := conversation.MessagePayload{ConversationID: "c9", MessageID: "m5", Ref: "r5", To: conversation.Primary, Delivery: conversation.DeliverySteer,
		Text: "look\n\n[Attached files — read them to see the content]\n- /workspace/attachments/screen.png\n", Files: files, IdempotencyKey: "post-5",
		Fingerprint: strings.Repeat("b", 64), CreatedAt: now}
	if inserted, err := store.InsertMessagePayload(ctx, withFiles); err != nil || !inserted {
		t.Fatalf("insert with files = %v %v", inserted, err)
	}
	if read, err := store.MessagePayload(ctx, "c9", "m5", "r5"); err != nil || read.Text != withFiles.Text || !reflect.DeepEqual(read.Files, files) {
		t.Fatalf("with files = %+v %v", read, err)
	}
	if byKey, err := store.CommandByKey(ctx, "c9", "post-5"); err != nil || byKey.Payload == nil || !reflect.DeepEqual(byKey.Payload.Files, files) {
		t.Fatalf("with files by key = %+v %v", byKey, err)
	}
	if read, err := store.MessagePayload(ctx, "c1", "m1", "r1"); err != nil || read.Files != nil {
		t.Fatalf("without files = %+v %v", read, err)
	}
	if _, err := store.database.Collection(ConversationMessagesCollection).DeleteMany(ctx, bson.M{"conversation_id": "c9"}); err != nil {
		t.Fatal(err) // the rest of this test counts the documents of other conversations
	}
	command, err := store.CommandByKey(ctx, "c1", "post-1")
	if err != nil || command.Operation != nil || command.Payload == nil || command.Payload.MessageID != "m1" || command.Payload.Ref != "r1" || command.Payload.Text != payload.Text {
		t.Fatalf("by key = %+v %v", command, err)
	}
	if edit, err := store.MessagePayload(ctx, "c1", "m1", "r4"); err != nil || edit.Text != "r4" || edit.IdempotencyKey != "" {
		t.Fatalf("by reference = %+v %v", edit, err)
	}
	if _, err := store.MessagePayload(ctx, "c1", "m1", "missing"); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("missing payload = %v", err)
	}
	reason, turn, generation := "agent_unavailable", "turn-1", 2
	outcome := conversation.Message{ConversationID: "c1", ID: "m1", PayloadRef: "r4", To: conversation.Primary, State: conversation.MessageFailed, StateReason: &reason,
		Delivery: conversation.DeliverySteer, Revision: 3, AcceptedAt: now, TurnID: &turn, Generation: &generation, FinishedAt: &now}
	if err := store.InsertMessageOutcome(ctx, outcome); err != nil {
		t.Fatalf("outcome insert = %v", err)
	}
	// A repeat of the same outcome is not an error, also with
	// sub-millisecond times a store round trip drops.
	repeat := outcome
	repeat.AcceptedAt = now.Add(123 * time.Microsecond)
	if err := store.InsertMessageOutcome(ctx, repeat); err != nil {
		t.Fatalf("repeated outcome = %v", err)
	}
	delivered := outcome
	delivered.State, delivered.StateReason = conversation.MessageDelivered, nil
	otherRef := outcome
	otherRef.PayloadRef = "r1"
	for name, different := range map[string]conversation.Message{"state": delivered, "payload": otherRef} {
		if err := store.InsertMessageOutcome(ctx, different); !errors.Is(err, conversation.ErrConflict) {
			t.Fatalf("an outcome with another %s = %v, want ErrConflict", name, err)
		}
	}
	stored, err := store.MessageOutcome(ctx, "c1", "m1")
	if err != nil || stored.State != conversation.MessageFailed || *stored.StateReason != reason || stored.Revision != 3 || *stored.Generation != 2 || stored.PayloadRef != "r4" {
		t.Fatalf("outcome = %+v %v", stored, err)
	}
	// Messages no longer expire: no document carries an expiry or its mark.
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx,
		bson.M{"$or": bson.A{bson.M{"expires_at": bson.M{"$exists": true}}, bson.M{"unexpired": bson.M{"$exists": true}}}}); err != nil || count != 0 {
		t.Fatalf("documents with an expiry: %d %v", count, err)
	}
	base := conversation.Conversation{OwnerID: "owner", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox", Status: conversation.StatusStopped, Revision: 1,
		CreatedAt: now, UpdatedAt: now, ActivityAt: now, Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}}}}
	for _, c := range []struct {
		id   string
		edit func(*conversation.Conversation)
	}{
		{"settled", func(*conversation.Conversation) {}},
		{"finished", func(p *conversation.Conversation) { p.Finished = []conversation.Message{outcome} }},
		{"linking", func(p *conversation.Conversation) {
			p.Participants[0].PendingLinks = []conversation.SubagentLink{{ID: "link|linking|primary|claude|s|t", ChildID: "t"}}
		}},
	} {
		p := base
		p.Participants = slices.Clone(base.Participants)
		p.ID, p.IdempotencyKey = c.id, c.id
		c.edit(&p)
		if inserted, err := store.InsertConversation(ctx, p); err != nil || !inserted {
			t.Fatalf("insert %s = %v %v", c.id, inserted, err)
		}
	}
	if finished, err := store.ConversationByID(ctx, "finished"); err != nil || len(finished.Finished) != 1 || finished.Finished[0].PayloadRef != "r4" {
		t.Fatalf("a stored Finished outcome must keep its payload reference: %+v %v", finished.Finished, err)
	}
	open, err := store.ListOpenConversations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range open {
		ids = append(ids, p.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"finished", "linking"}) {
		t.Fatalf("open = %v, want the unsettled ended conversations", ids)
	}
}

// One open conversation per sandbox. The claim is
// open_session, unique among stored conversations: a second open one on
// the same sandbox is refused as busy, an ended one (no claim) is not in
// the way, and a duplicate idempotency key stays a replay. The pre-check
// also finds an open conversation stored before the claim existed.
func TestOneOpenConversationPerSandbox(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	open := func(id, key, sandbox string, status conversation.Status) conversation.Conversation {
		c := conversation.Conversation{ID: id, OwnerID: "owner", IdempotencyKey: key, Fingerprint: strings.Repeat("f", 64), SessionID: sandbox,
			Status: status, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high"}, State: conversation.AgentPending}}}
		if !status.Terminal() {
			c.OpenSession = sandbox
		}
		return c
	}
	if inserted, err := store.InsertConversation(ctx, open("ended", "k-ended", "sandbox-a", conversation.StatusStopped)); err != nil || !inserted {
		t.Fatalf("ended = %v %v", inserted, err)
	}
	if busy, err := store.OpenConversationOn(ctx, "sandbox-a"); err != nil || busy {
		t.Fatalf("an ended conversation holds the sandbox: %v %v", busy, err)
	}
	if inserted, err := store.InsertConversation(ctx, open("first", "k-first", "sandbox-a", conversation.StatusProvisioning)); err != nil || !inserted {
		t.Fatalf("first = %v %v", inserted, err)
	}
	if _, err := store.InsertConversation(ctx, open("second", "k-second", "sandbox-a", conversation.StatusProvisioning)); !errors.Is(err, conversation.ErrSandboxBusy) {
		t.Fatalf("second open conversation on the sandbox = %v, want busy", err)
	}
	if inserted, err := store.InsertConversation(ctx, open("replay", "k-first", "sandbox-b", conversation.StatusProvisioning)); err != nil || inserted {
		t.Fatalf("a reused key = %v %v, want a replay", inserted, err)
	}
	// Once the first ends, its claim is gone.
	first, _ := store.ConversationByID(ctx, "first")
	first.Status, first.OpenSession, first.Revision = conversation.StatusStopped, "", 2
	if ok, err := store.ReplaceConversation(ctx, first); err != nil || !ok {
		t.Fatalf("end = %v %v", ok, err)
	}
	if inserted, err := store.InsertConversation(ctx, open("third", "k-third", "sandbox-a", conversation.StatusProvisioning)); err != nil || !inserted {
		t.Fatalf("after the first ended = %v %v", inserted, err)
	}
	// Stored before the claim: found by its status.
	legacy := open("legacy", "k-legacy", "sandbox-c", conversation.StatusActive)
	legacy.OpenSession = ""
	if inserted, err := store.InsertConversation(ctx, legacy); err != nil || !inserted {
		t.Fatalf("legacy = %v %v", inserted, err)
	}
	if busy, err := store.OpenConversationOn(ctx, "sandbox-c"); err != nil || !busy {
		t.Fatalf("an open conversation without the claim = %v %v", busy, err)
	}
}

func TestCanonicalConversationClaimOutlivesTheOpenClaim(t *testing.T) {
	store := pairMongoStore(t)
	makeConversation := func(id string) conversation.Conversation {
		now := time.Now().UTC().Truncate(time.Millisecond)
		return conversation.Conversation{
			ID: id, OwnerID: "owner", IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64),
			SessionID: "launch", LaunchSession: "launch", Status: conversation.StatusStopped,
			Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentStopped}},
		}
	}
	first := makeConversation("canonical")
	if inserted, err := store.InsertConversation(t.Context(), first); err != nil || !inserted {
		t.Fatalf("insert canonical stopped conversation: %t %v", inserted, err)
	}
	second := makeConversation("second")
	second.Status, second.OpenSession = conversation.StatusActive, "launch"
	if _, err := store.InsertConversation(t.Context(), second); !errors.Is(err, conversation.ErrSandboxBusy) {
		t.Fatalf("second Conversation on the same launch: %v", err)
	}
	archive := makeConversation("archive")
	archive.LaunchSession = ""
	if inserted, err := store.InsertConversation(t.Context(), archive); err != nil || !inserted {
		t.Fatalf("archive history row: %t %v", inserted, err)
	}
	items, err := store.ConversationsOn(t.Context(), "owner", "launch")
	if err != nil || len(items) != 2 {
		t.Fatalf("history membership = %+v, %v", items, err)
	}
	for _, item := range items {
		if item.Canonical != (item.ID == first.ID) {
			t.Fatalf("incorrect canonical history projection: %+v", item)
		}
	}
	// A prior Manager can write another open record without the launch
	// field. Forward recovery must save and close it without colliding with
	// the stopped canonical row.
	reopened := makeConversation("reopened-by-prior-manager")
	reopened.LaunchSession, reopened.OpenSession = "", reopened.SessionID
	reopened.Status, reopened.StopStatus, reopened.StopReason = conversation.StatusActive, conversation.StatusStopped, "owner_stopped"
	if inserted, err := store.InsertConversation(t.Context(), reopened); err != nil || !inserted {
		t.Fatalf("insert the record written by the prior Manager: %t %v", inserted, err)
	}
	service := conversation.NewService(store, nil, nil, nil)
	defer service.Close()
	if err := service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		saved, err := store.ConversationByID(t.Context(), reopened.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Status == conversation.StatusStopped {
			if saved.LaunchSession != "" || saved.OpenSession != "" || saved.Revision <= reopened.Revision {
				t.Fatalf("recovery changed launch ownership: %+v", saved)
			}
			break
		}
		select {
		case <-timeout:
			t.Fatal("forward recovery could not save the stop in Mongo")
		case <-ticker.C:
		}
	}
}

// An operation's command shares the message key space:
// a key names one message or one operation per conversation, the lookup
// tells which, and its outcome is stored once and expires with the
// conversation's messages.
func TestConversationOperationsPersist(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	payload := conversation.MessagePayload{ConversationID: "c1", MessageID: "m1", Ref: "r1", To: conversation.Primary, Delivery: conversation.DeliverySteer,
		Text: "text", IdempotencyKey: "message-key", Fingerprint: strings.Repeat("a", 64), CreatedAt: now}
	if inserted, err := store.InsertMessagePayload(ctx, payload); err != nil || !inserted {
		t.Fatalf("payload = %v %v", inserted, err)
	}
	command := conversation.OperationCommand{ConversationID: "c1", OperationID: "o1", Kind: conversation.OperationCancel, Role: conversation.Primary,
		ExpectedTurnID: "turn-1", IdempotencyKey: "cancel-key", Fingerprint: strings.Repeat("b", 64), CreatedAt: now}
	if inserted, err := store.InsertOperationCommand(ctx, command); err != nil || !inserted {
		t.Fatalf("command = %v %v", inserted, err)
	}
	if inserted, err := store.InsertOperationCommand(ctx, command); err != nil || inserted {
		t.Fatalf("the same operation must not be stored twice: %v %v", inserted, err)
	}
	taken := command
	taken.OperationID, taken.IdempotencyKey = "o2", "message-key"
	if inserted, err := store.InsertOperationCommand(ctx, taken); err != nil || inserted {
		t.Fatalf("a message's key must not name an operation: %v %v", inserted, err)
	}
	reused := payload
	reused.MessageID, reused.Ref, reused.IdempotencyKey = "m2", "r2", "cancel-key"
	if inserted, err := store.InsertMessagePayload(ctx, reused); err != nil || inserted {
		t.Fatalf("an operation's key must not name a message: %v %v", inserted, err)
	}
	found, err := store.CommandByKey(ctx, "c1", "cancel-key")
	if err != nil || found.Payload != nil || found.Operation == nil || *found.Operation != command {
		t.Fatalf("by key = %+v %v", found, err)
	}
	if _, err := store.CommandByKey(ctx, "c2", "cancel-key"); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("keys are per conversation: %v", err)
	}
	turn := "turn-1"
	outcome := conversation.Operation{ConversationID: "c1", ID: "o1", Kind: conversation.OperationCancel, Role: conversation.Primary, State: conversation.OperationCompleted,
		TargetTurnID: &turn, RequestedAt: now, CompletedAt: &now, Generation: 2,
		Request: &conversation.OperationRequest{Generation: 2, ExecutionID: "e1", RPCID: 7},
		Answer:  &conversation.OperationAnswer{Outcome: "accepted", At: now}, TargetEnd: &conversation.OperationTurnEnd{Status: "completed", At: now}}
	if err := store.InsertOperationOutcome(ctx, outcome); err != nil {
		t.Fatalf("outcome = %v", err)
	}
	repeat := outcome
	repeat.RequestedAt = now.Add(123 * time.Microsecond)
	if err := store.InsertOperationOutcome(ctx, repeat); err != nil {
		t.Fatalf("repeated outcome = %v", err)
	}
	failed := outcome
	failed.State = conversation.OperationFailed
	if err := store.InsertOperationOutcome(ctx, failed); !errors.Is(err, conversation.ErrConflict) {
		t.Fatalf("another outcome = %v, want ErrConflict", err)
	}
	stored, err := store.OperationOutcome(ctx, "c1", "o1")
	if err != nil || !conversation.SameOperationOutcome(stored, outcome) {
		t.Fatalf("stored outcome = %+v %v", stored, err)
	}
	// The validator: an operation document names its operation.
	if _, err := store.database.Collection(ConversationMessagesCollection).InsertOne(ctx, bson.M{"_id": "c1/op/x", "kind": operationCommandKind, "conversation_id": "c1"}); err == nil {
		t.Fatal("an operation document without operation_id was stored")
	}
	if _, err := store.database.Collection(ConversationMessagesCollection).InsertOne(ctx, bson.M{"_id": "c1/x", "kind": messageOutcomeKind, "conversation_id": "c1", "operation_id": "o"}); err == nil {
		t.Fatal("a message document without message_id was stored")
	}
}

// conversationTurnDataPersists: a participant's totals, last
// turn, Codex running sum and open turn's usage come back exactly, a
// measured 0 stays 0 (never absent), and the empty totals of a new
// conversation stay present: only a document without them is incomplete.
// An older document without the usage fields
// reads them as absent, and the snapshot shows its totals incomplete.
func conversationTurnDataPersists(t *testing.T, store *Store) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	n := func(v int64) *int64 { return &v }
	cost := 0.25
	zero := int64(0)
	free := 0.0 // a measured 0 cost (a Claude {} report that cost nothing)
	duration := int64(1200)
	full := conversation.Participant{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high"}, State: conversation.AgentWorking, Generation: 2,
		ConversationID: "thread-1", ConversationStarted: true, TurnID: "turn-3",
		Totals: &conversation.UsageTotals{Usage: conversation.Usage{InputTokens: n(120), CachedInputTokens: &zero, OutputTokens: n(21), ReasoningOutputTokens: n(6), CostUSD: &cost},
			Incomplete: []string{"reasoning_output_tokens"}},
		LastTurn: &conversation.LastTurn{TurnID: "turn-2", Generation: 2, Kind: "user", Status: "completed", Selection: conversation.Selection{Model: "gpt", Effort: "high", ServiceTier: "fast"},
			StartedAt: &now, CompletedAt: &now, DurationMS: &duration, Usage: &conversation.Usage{InputTokens: n(40), CachedInputTokens: &zero, OutputTokens: n(7), CostUSD: &free},
			UsageIncomplete: []string{"reasoning_output_tokens"}, OutputGap: true, Reason: "end_not_observed", Failure: "turn failed"},
		UsageMark: &conversation.UsageMark{ThreadID: "thread-1", Generation: 2, Total: conversation.Usage{InputTokens: n(120), CachedInputTokens: &zero, OutputTokens: n(21)}, Gap: true,
			Behind: []string{"output_tokens"}},
		TurnUsage: &conversation.TurnUsage{Usage: conversation.Usage{InputTokens: n(40)}, Incomplete: []string{"output_tokens"}, Gap: true}}
	fresh := conversation.Participant{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "high"}, State: conversation.AgentIdle,
		Totals: &conversation.UsageTotals{}}
	c := conversation.Conversation{ID: "turn-data", OwnerID: "owner", IdempotencyKey: "turn-data", Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox-turn-data",
		Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now, Participants: []conversation.Participant{full, fresh}}
	if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
		t.Fatalf("insert = %v %v", inserted, err)
	}
	check := func(loaded conversation.Conversation) {
		t.Helper()
		a, b := loaded.Participants[0], loaded.Participants[1]
		if !reflect.DeepEqual(a.Totals, full.Totals) || !reflect.DeepEqual(a.UsageMark, full.UsageMark) || !reflect.DeepEqual(a.TurnUsage, full.TurnUsage) {
			t.Fatalf("usage = %+v %+v %+v", a.Totals, a.UsageMark, a.TurnUsage)
		}
		if a.LastTurn == nil || !a.LastTurn.StartedAt.Equal(now) || !a.LastTurn.CompletedAt.Equal(now) {
			t.Fatalf("last turn = %+v", a.LastTurn)
		}
		last, want := *a.LastTurn, *full.LastTurn
		last.StartedAt, last.CompletedAt, want.StartedAt, want.CompletedAt = nil, nil, nil, nil
		if !reflect.DeepEqual(last, want) {
			t.Fatalf("last turn = %+v, want %+v", last, want)
		}
		if b.Totals == nil || b.LastTurn != nil || b.UsageMark != nil {
			t.Fatalf("a new participant's empty totals must stay present: %+v", b)
		}
		snapshot := loaded.Snapshot()
		if got := snapshot.Participants[1].UsageTotals; len(got.Incomplete) != 0 || got.Usage != (conversation.Usage{}) {
			t.Fatalf("new participant totals = %+v", got)
		}
	}
	loaded, err := store.ConversationByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(loaded)
	loaded.Revision++
	if ok, err := store.ReplaceConversation(ctx, loaded); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	again, err := store.ConversationByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(again)
	// What the older release writes back: the document without
	// the fields it does not know.
	sessions := store.database.Collection(ConversationsCollection)
	if _, err := sessions.UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$unset": bson.M{"agents.0.usage_totals": "", "agents.0.last_turn": "", "agents.0.usage_mark": "",
		"agents.0.turn_usage": "", "agents.1.usage_totals": ""}}); err != nil {
		t.Fatal(err)
	}
	dropped, err := store.ConversationByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	for index, participant := range dropped.Snapshot().Participants {
		if a := dropped.Participants[index]; a.Totals != nil || a.UsageMark != nil || a.TurnUsage != nil {
			t.Fatalf("dropped fields read back: %+v", a)
		}
		want := []string{"input_tokens", "cached_input_tokens", "output_tokens", "reasoning_output_tokens"}
		if participant.Agent.Kind == "claude" {
			want = []string{"input_tokens", "cached_input_tokens", "cache_creation_input_tokens", "output_tokens", "cost_usd"}
		}
		if !slices.Equal(participant.UsageTotals.Incomplete, want) {
			t.Fatalf("%s totals after the drop = %+v, want incomplete %v", participant.Role, participant.UsageTotals, want)
		}
	}
}
