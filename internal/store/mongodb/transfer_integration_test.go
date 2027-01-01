//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// rawMongoStore connects to an isolated database without initializing it:
// the test writes the base an earlier release left.
func rawMongoStore(t *testing.T) *Store {
	t.Helper()
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI unavailable")
	}
	uri, database := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	store, err := Connect(t.Context(), uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// Tests of individual collections use the production validators and indexes
// in a fresh database. Startup and migration tests still open the full store.
func mongoStoreWithCollections(t *testing.T, names ...string) (*Store, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	store := rawMongoStore(t)
	validators := collectionValidators()
	for _, name := range names {
		validator, ok := validators[name]
		if !ok {
			t.Fatalf("missing validator for %s", name)
		}
		if err := store.database.CreateCollection(ctx, name, validatedCollectionOptions(validator)); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if err := store.ensureIndexesOf(ctx, names); err != nil {
		t.Fatal(err)
	}
	return store, ctx
}

// The validators and indexes of the release before the transfer, as it
// created them.
func legacyEventValidator() bson.M {
	return jsonSchema([]string{"pair_id", "seq", "type", "at", "expires_at"}, bson.M{
		"pair_id": bson.M{"bsonType": "string", "minLength": 1}, "seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
		"type": bson.M{"bsonType": "string", "minLength": 1}, "at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
	})
}

func legacyMessageValidator() bson.M {
	schema := jsonSchema([]string{"kind", "conversation_id"}, bson.M{
		"kind":            bson.M{"enum": bson.A{messagePayloadKind, messageOutcomeKind, operationCommandKind, operationOutcomeKind}},
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1}, "message_id": bson.M{"bsonType": "string", "minLength": 1},
		"operation_id": bson.M{"bsonType": "string", "minLength": 1},
		"expires_at":   bson.M{"bsonType": "date"}, "unexpired": bson.M{"bsonType": "bool"},
	})
	schema["$jsonSchema"].(bson.M)["anyOf"] = bson.A{
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{messagePayloadKind, messageOutcomeKind}}}, "required": bson.A{"message_id"}},
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{operationCommandKind, operationOutcomeKind}}}, "required": bson.A{"operation_id"}},
	}
	return schema
}

// writeLegacyBase writes what the release before the transfer stored: an
// open conversation with an unpublished outbox, an ended one with its
// message expiry, events and messages with their terms, the owners'
// settings, and that release's validators and indexes.
func writeLegacyBase(t *testing.T, store *Store, now time.Time) {
	t.Helper()
	ctx, db := t.Context(), store.database
	create := func(name string, validator bson.M) {
		if err := db.CreateCollection(ctx, name, options.CreateCollection().SetValidator(validator).SetValidationLevel("strict").SetValidationAction("error")); err != nil {
			t.Fatal(err)
		}
	}
	create(legacyConversationsCollection, conversationValidator())
	create(legacyEventsCollection, legacyEventValidator())
	create(ConversationMessagesCollection, legacyMessageValidator())
	indexes := map[string][]mongo.IndexModel{
		legacyConversationsCollection: {
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("owner_idempotency_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "status", Value: 1}}, Options: options.Index().SetName("pair_status")},
		},
		legacyEventsCollection: {
			{Keys: bson.D{{Key: "pair_id", Value: 1}, {Key: "seq", Value: 1}}, Options: options.Index().SetName("pair_seq_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		ConversationMessagesCollection: {
			{Keys: bson.D{{Key: "unexpired", Value: 1}, {Key: "conversation_id", Value: 1}}, Options: options.Index().SetName("unexpired_conversation").SetPartialFilterExpression(bson.M{"unexpired": true})},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
	}
	for name, models := range indexes {
		if _, err := db.Collection(name).Indexes().CreateMany(ctx, models); err != nil {
			t.Fatal(err)
		}
	}
	agent := func(role, kind string) bson.M {
		return bson.M{"role": role, "spec": bson.M{"kind": kind, "model": "m", "effort": "high"}, "state": "ready", "generation": int64(1), "execution_id": "e-" + role, "cursor": int64(4)}
	}
	expiry := now.Add(30 * 24 * time.Hour)
	states := []any{
		bson.M{"_id": "open", "owner_id": "owner", "idempotency_key": "k-open", "fingerprint": strings.Repeat("f", 64), "session_id": "sandbox-1", "status": "active",
			"agents": bson.A{agent("primary", "claude"), agent("peer", "codex")}, "event_seq": int64(3), "revision": int64(5), "save_id": "abcd",
			"created_at": now, "updated_at": now, "activity_at": now, "events_order": "state_first",
			"outbox": bson.A{bson.M{"pair_id": "open", "seq": int64(3), "type": "agent.text", "role": "primary", "agent": "claude", "at": now, "data": bson.M{"text": "unpublished"}}}},
		bson.M{"_id": "ended", "owner_id": "owner", "idempotency_key": "k-ended", "fingerprint": strings.Repeat("f", 64), "session_id": "sandbox-2", "status": "stopped",
			"agents": bson.A{agent("primary", "claude")}, "event_seq": int64(1), "revision": int64(9), "created_at": now, "updated_at": now, "activity_at": now,
			"stopped_at": now, "messages_expire_at": expiry, "messages_expired": true},
	}
	if _, err := db.Collection(legacyConversationsCollection).InsertMany(ctx, states); err != nil {
		t.Fatal(err)
	}
	var events []any
	for _, e := range []struct {
		conversation string
		seq          int64
	}{{"open", 1}, {"open", 2}, {"ended", 1}} {
		events = append(events, bson.M{"_id": e.conversation + ":" + strings.Repeat("0", 19) + string(rune('0'+e.seq)), "pair_id": e.conversation, "seq": e.seq,
			"type": "agent.text", "role": "primary", "agent": "claude", "at": now, "data": bson.M{"text": "stored"}, "expires_at": expiry})
	}
	if _, err := db.Collection(legacyEventsCollection).InsertMany(ctx, events); err != nil {
		t.Fatal(err)
	}
	messages := []any{
		bson.M{"_id": "ended/m1/r1", "kind": messagePayloadKind, "conversation_id": "ended", "message_id": "m1", "ref": "r1", "to": "primary", "delivery": "steer",
			"text": "hello", "idempotency_key": "send-1", "fingerprint": strings.Repeat("a", 64), "created_at": now, "expires_at": expiry},
		bson.M{"_id": "open/m1/r1", "kind": messagePayloadKind, "conversation_id": "open", "message_id": "m1", "ref": "r1", "to": "primary", "delivery": "steer",
			"text": "hi", "created_at": now, "unexpired": true},
	}
	if _, err := db.Collection(ConversationMessagesCollection).InsertMany(ctx, messages); err != nil {
		t.Fatal(err)
	}
	settings := transferredPairSettings()
	if _, err := db.Collection(InstallationsCollection).InsertOne(ctx, bson.M{"_id": "installation", "installation_id": strings.Repeat("1", 32), "created_at": now,
		legacySettingsField: bson.M{pairSettingsKey("owner"): settings}}); err != nil {
		t.Fatal(err)
	}
}

func transferredPairSettings() bson.D {
	return bson.D{{Key: "revision", Value: int64(1)}, {Key: "idle_minutes", Value: 15},
		{Key: "max_message_chars", Value: 20_000}, {Key: "queue_limit", Value: 10}, {Key: "messages_per_minute", Value: 10}}
}

func storedCollectionNames(t *testing.T, store *Store) []string {
	t.Helper()
	names, err := store.database.ListCollectionNames(t.Context(), bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	return names
}

func indexNames(t *testing.T, store *Store, collection string) []string {
	t.Helper()
	specs, err := store.database.Collection(collection).Indexes().ListSpecifications(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	slices.Sort(names)
	return names
}

// requireTransferred checks a base carried over: the current names only,
// no term anywhere, the outbox events and settings readable, the release
// before refused by the marker.
func requireTransferred(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	names := storedCollectionNames(t, store)
	for _, old := range []string{legacyConversationsCollection, legacyEventsCollection} {
		if slices.Contains(names, old) {
			t.Fatalf("old collection %s remains: %v", old, names)
		}
	}
	for collection, field := range map[string]string{ConversationEventsCollection: "pair_id", ConversationsCollection: "outbox.pair_id"} {
		if count, err := store.database.Collection(collection).CountDocuments(ctx, bson.M{field: bson.M{"$exists": true}}); err != nil || count != 0 {
			t.Fatalf("%s documents with %s: %d %v", collection, field, count, err)
		}
	}
	for collection, field := range map[string]string{ConversationEventsCollection: "expires_at", ConversationMessagesCollection: "expires_at", ConversationsCollection: "messages_expire_at"} {
		if count, err := store.database.Collection(collection).CountDocuments(ctx, bson.M{field: bson.M{"$exists": true}}); err != nil || count != 0 {
			t.Fatalf("%s documents with %s: %d %v", collection, field, count, err)
		}
	}
	if got := indexNames(t, store, ConversationEventsCollection); !slices.Equal(got, []string{"_id_", "at_order", "conversation_seq_unique"}) {
		t.Fatalf("event indexes = %v", got)
	}
	if got := indexNames(t, store, ConversationsCollection); slices.Contains(got, "pair_status") || !slices.Contains(got, "conversation_status") {
		t.Fatalf("state indexes = %v", got)
	}
	if got := indexNames(t, store, ConversationMessagesCollection); slices.Contains(got, "expires_at_ttl") || slices.Contains(got, "unexpired_conversation") {
		t.Fatalf("message indexes = %v", got)
	}
	open, err := store.ConversationByID(ctx, "open")
	if err != nil || len(open.Outbox) != 1 || open.Outbox[0].ConversationID != "open" || open.Outbox[0].Data["text"] != "unpublished" || open.Revision != 5 {
		t.Fatalf("open conversation = %+v %v", open.Outbox, err)
	}
	events, err := store.ConversationEventsAfter(ctx, "open", 0, 10)
	if err != nil || len(events) != 2 || events[0].ConversationID != "open" || events[1].Seq != 2 {
		t.Fatalf("events = %+v %v", events, err)
	}
	assertRetiredPairSettings(t, store, "owner", transferredPairSettings())
	if _, err := store.CommandByKey(ctx, "ended", "send-1"); err != nil {
		t.Fatalf("message key after the transfer: %v", err)
	}
	// The release before refuses this base: its preflight finds a document
	// its message validator does not accept.
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(ctx, bson.M{"$nor": bson.A{legacyMessageValidator()}}); err != nil || count != 1 {
		t.Fatalf("documents the release before refuses: %d %v", count, err)
	}
	var marker storageMarker
	if err := store.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"_id": storageMarkerID}).Decode(&marker); err != nil || marker.TransferCompletedAt == nil {
		t.Fatalf("marker = %+v %v", marker, err)
	}
}

func transferAndInitialize(t *testing.T, store *Store) error {
	t.Helper()
	if err := store.TransferConversationStorage(t.Context()); err != nil {
		return err
	}
	return store.Initialize(t.Context())
}

// A base the release before wrote is carried over at start, and a second
// start changes nothing.
func TestTransferCarriesTheEarlierBaseOver(t *testing.T) {
	store := rawMongoStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	writeLegacyBase(t, store, now)
	started := time.Now()
	if err := transferAndInitialize(t, store); err != nil {
		t.Fatal(err)
	}
	t.Logf("transfer and initialize of the test base: %v", time.Since(started))
	requireTransferred(t, store)
	var before storageMarker
	_ = store.database.Collection(ConversationMessagesCollection).FindOne(t.Context(), bson.M{"_id": storageMarkerID}).Decode(&before)
	if err := transferAndInitialize(t, store); err != nil {
		t.Fatalf("second start: %v", err)
	}
	requireTransferred(t, store)
	var after storageMarker
	_ = store.database.Collection(ConversationMessagesCollection).FindOne(t.Context(), bson.M{"_id": storageMarkerID}).Decode(&after)
	if !after.TransferCompletedAt.Equal(*before.TransferCompletedAt) {
		t.Fatalf("the second start transferred again: %v, was %v", after.TransferCompletedAt, before.TransferCompletedAt)
	}
}

// A transfer interrupted after the namespaces moved, before the fields and
// indexes were done, is finished by the next start.
func TestInterruptedTransferIsFinishedByTheNextStart(t *testing.T) {
	store := rawMongoStore(t)
	writeLegacyBase(t, store, time.Now().UTC().Truncate(time.Millisecond))
	ctx := t.Context()
	// What the interrupted start did: the marker, the TTL indexes, the
	// namespace of the events and of the states.
	if err := store.writeStorageMarker(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := store.dropIndexIfExists(ctx, legacyEventsCollection, "expires_at_ttl"); err != nil {
		t.Fatal(err)
	}
	for old, current := range map[string]string{legacyConversationsCollection: ConversationsCollection, legacyEventsCollection: ConversationEventsCollection} {
		command := bson.D{{Key: "renameCollection", Value: store.database.Name() + "." + old}, {Key: "to", Value: store.database.Name() + "." + current}}
		if err := store.client.Database("admin").RunCommand(ctx, command).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := transferAndInitialize(t, store); err != nil {
		t.Fatal(err)
	}
	requireTransferred(t, store)
}

// A collection under both names is an error before any write: no marker,
// nothing renamed.
func TestBothNamesAreAnErrorBeforeAnyWrite(t *testing.T) {
	store := rawMongoStore(t)
	writeLegacyBase(t, store, time.Now().UTC().Truncate(time.Millisecond))
	if err := store.database.CreateCollection(t.Context(), ConversationEventsCollection); err != nil {
		t.Fatal(err)
	}
	before := storedCollectionNames(t, store)
	if err := store.TransferConversationStorage(t.Context()); !errors.Is(err, ErrStorageNamesConflict) {
		t.Fatalf("transfer = %v, want ErrStorageNamesConflict", err)
	}
	if after := storedCollectionNames(t, store); !slices.Equal(after, before) {
		t.Fatalf("collections changed: %v, were %v", after, before)
	}
	if count, err := store.database.Collection(ConversationMessagesCollection).CountDocuments(t.Context(), bson.M{"_id": storageMarkerID}); err != nil || count != 0 {
		t.Fatalf("marker written: %d %v", count, err)
	}
}

// A new installation gets the current names and the marker, nothing else
// to carry over.
func TestNewInstallationStartsWithTheCurrentNames(t *testing.T) {
	store := rawMongoStore(t)
	if err := transferAndInitialize(t, store); err != nil {
		t.Fatal(err)
	}
	names := storedCollectionNames(t, store)
	for _, name := range []string{ConversationsCollection, ConversationEventsCollection, ConversationMessagesCollection, ConversationRetentionCollection} {
		if !slices.Contains(names, name) {
			t.Fatalf("%s missing: %v", name, names)
		}
	}
	if slices.Contains(names, legacyConversationsCollection) || slices.Contains(names, legacyEventsCollection) {
		t.Fatalf("old names created: %v", names)
	}
	var marker storageMarker
	if err := store.database.Collection(ConversationMessagesCollection).FindOne(t.Context(), bson.M{"_id": storageMarkerID}).Decode(&marker); err != nil || marker.TransferCompletedAt == nil {
		t.Fatalf("marker = %+v %v", marker, err)
	}
}

// The transfer itself leaves the carried-over collections ready: their
// documents checked once, their current validators strict, the indexes of
// the current names built, in its own budget. Its batches go past one
// batch and resume after the last one written.
func TestTransferSettlesValidatorsAndIndexesInItsBudget(t *testing.T) {
	store := rawMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	writeLegacyBase(t, store, now)
	const extra = 2*transferBatch + 7
	batch := make([]any, 0, extra)
	for seq := 1; seq <= extra; seq++ {
		batch = append(batch, bson.M{"_id": "many:" + strings.Repeat("0", 10) + time.Duration(seq).String(), "pair_id": "many", "seq": int64(seq), "type": "agent.text",
			"at": now, "data": bson.M{"text": "t"}, "expires_at": now.Add(time.Hour)})
	}
	if _, err := store.database.Collection(legacyEventsCollection).InsertMany(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := store.TransferConversationStorage(ctx); err != nil {
		t.Fatal(err)
	}
	if count, err := store.database.Collection(ConversationEventsCollection).CountDocuments(ctx, bson.M{"conversation_id": "many"}); err != nil || count != extra {
		t.Fatalf("carried over %d of %d, %v", count, extra, err)
	}
	if got := indexNames(t, store, ConversationEventsCollection); !slices.Equal(got, []string{"_id_", "at_order", "conversation_seq_unique"}) {
		t.Fatalf("event indexes after the transfer alone = %v", got)
	}
	current, err := store.currentValidators(ctx)
	if err != nil {
		t.Fatal(err)
	}
	validators := collectionValidators()
	for _, name := range []string{ConversationEventsCollection, ConversationsCollection, ConversationMessagesCollection} {
		if !current[name].enforces(validators[name]) {
			t.Fatalf("%s is not under its current validator after the transfer: %+v", name, current[name])
		}
	}
}

// A start reads no collection its current validator already guards; a
// changed schema is read once, and a document it refuses stops the start.
func TestStartReadsOnlyACollectionWhoseSchemaChanged(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	var changes atomic.Int32
	start := storeWith(t, store, "validator-restart", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "collMod" {
			if name := e.Command.Lookup("collMod").StringValue(); name != ConversationEventsCollection {
				t.Errorf("unexpected collMod on %s", name)
			}
			changes.Add(1)
		}
	}})
	target := conversationEventValidator()
	withMinimum := func(n any) bson.M {
		v := conversationEventValidator()
		v["$jsonSchema"].(bson.M)["properties"].(bson.M)["seq"].(bson.M)["minimum"] = n
		return v
	}
	for _, tc := range []struct {
		name   string
		option bson.E
		want   int32
	}{
		{"changed minimum", bson.E{Key: "validator", Value: withMinimum(0)}, 1},
		{"disabled validation", bson.E{Key: "validationLevel", Value: "off"}, 1},
		{"warnings only", bson.E{Key: "validationAction", Value: "warn"}, 1},
		{"equivalent double", bson.E{Key: "validator", Value: withMinimum(1.0)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.database.RunCommand(ctx, bson.D{{Key: "collMod", Value: ConversationEventsCollection}, tc.option}).Err(); err != nil {
				t.Fatal(err)
			}
			if err := start.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			if got := changes.Swap(0); got != tc.want {
				t.Fatalf("collMod count = %d, want %d", got, tc.want)
			}
			current, err := store.currentValidators(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !current[ConversationEventsCollection].enforces(target) {
				t.Fatal("event validation was not restored")
			}
		})
	}
	// A document no validator would accept, written past validation: a
	// start with the schema unchanged does not read the collection for it.
	if err := store.database.RunCommand(ctx, bson.D{{Key: "insert", Value: ConversationEventsCollection},
		{Key: "documents", Value: bson.A{bson.M{"_id": "foreign", "note": "not an event"}}}, {Key: "bypassDocumentValidation", Value: true}}).Err(); err != nil {
		t.Fatal(err)
	}
	// Rebuild the target maps repeatedly to vary BSON key order.
	for i := range 20 {
		if err := start.Initialize(ctx); err != nil {
			t.Fatalf("unchanged start %d read the history: %v", i+1, err)
		}
		if got := changes.Swap(0); got != 0 {
			t.Fatalf("unchanged start %d: %d collMod commands", i+1, got)
		}
	}
	// Another schema stored (as a release before or after would): read once.
	if err := store.setValidator(ctx, ConversationEventsCollection, legacyEventValidator()); err != nil {
		t.Fatal(err)
	}
	var incompatible *IncompatibleStorageError
	if err := store.Initialize(ctx); !errors.As(err, &incompatible) || incompatible.Collections[ConversationEventsCollection] != 1 {
		t.Fatalf("a changed schema was not checked: %v", err)
	}
}
