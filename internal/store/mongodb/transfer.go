package mongodb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The stored names of conversations lost "pair": the collections
// pair_sessions and pair_events became conversations and
// conversation_events, the event field pair_id (in the events and in the
// states' outboxes) conversation_id, the installation field pair_settings
// conversation_settings. Events and messages no longer expire.
//
// TransferConversationStorage carries a base written by a release before
// that over when V1 starts: under the Manager lock, before Initialize. Every
// step is found done or not by what is stored, and safe to repeat, so a
// transfer interrupted anywhere is finished by the next start. A base with
// both an old and a new name is never merged: that is an error before any
// write.
//
// The storage marker, a document of conversation_messages, is written
// before the first change of the old names. A release before the transfer
// refuses to start on a base holding it (its schema preflight does not
// accept the marker), so it never creates empty pair_* collections beside
// the carried-over history.

const (
	legacyConversationsCollection = "pair_sessions"
	legacyEventsCollection        = "pair_events"
	legacySettingsField           = "pair_settings"

	storageMarkerKind = "storage_marker"
	storageMarkerID   = "storage_marker"

	// transferBatch bounds the documents one rewrite step changes.
	transferBatch = 5000
)

// ErrStorageNamesConflict: a collection exists under both its old and its
// new name (or the settings under both fields). The transfer does not
// merge them.
var ErrStorageNamesConflict = errors.New("conversation storage exists under both its old and its new names")

// storageMarker is the stored marker of the conversation storage format.
type storageMarker struct {
	ID                  string     `bson:"_id"`
	Kind                string     `bson:"kind"`
	CreatedAt           time.Time  `bson:"created_at"`
	TransferCompletedAt *time.Time `bson:"transfer_completed_at,omitempty"`
}

// TransferConversationStorage brings the stored conversations to the
// current names (see above); ctx bounds the whole transfer. On a new
// installation it only writes the marker.
func (s *Store) TransferConversationStorage(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	names, err := s.database.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return fmt.Errorf("list collections for the conversation storage transfer: %w", err)
	}
	exists := map[string]bool{}
	for _, name := range names {
		exists[name] = true
	}
	// 1. Read-only classification: nothing is written when a name exists
	// twice.
	for old, current := range map[string]string{legacyConversationsCollection: ConversationsCollection, legacyEventsCollection: ConversationEventsCollection} {
		if exists[old] && exists[current] {
			return fmt.Errorf("%w: %s and %s", ErrStorageNamesConflict, old, current)
		}
	}
	installation, err := s.installationFields(ctx)
	if err != nil {
		return err
	}
	if installation[legacySettingsField] && installation[conversationSettingsField] {
		return fmt.Errorf("%w: installations.%s and installations.%s", ErrStorageNamesConflict, legacySettingsField, conversationSettingsField)
	}
	marker, err := s.storageMarker(ctx, exists[ConversationMessagesCollection])
	if err != nil {
		return err
	}
	if marker != nil && marker.TransferCompletedAt != nil && !exists[legacyConversationsCollection] && !exists[legacyEventsCollection] && !installation[legacySettingsField] {
		return nil // transferred, or created with the current names
	}
	// 2. The marker, with the validator that accepts it, before any change.
	if err := s.writeStorageMarker(ctx, exists[ConversationMessagesCollection]); err != nil {
		return err
	}
	// 3. Events and messages no longer expire: their TTL indexes go first,
	// so nothing expires while the rest is carried over.
	for _, collection := range []string{legacyEventsCollection, ConversationEventsCollection, ConversationMessagesCollection} {
		for _, index := range []string{"expires_at_ttl", "unexpired_conversation"} {
			if err := s.dropIndexIfExists(ctx, collection, index); err != nil {
				return err
			}
		}
	}
	// 4. The namespaces.
	for old, current := range map[string]string{legacyConversationsCollection: ConversationsCollection, legacyEventsCollection: ConversationEventsCollection} {
		if !exists[old] {
			continue
		}
		command := bson.D{{Key: "renameCollection", Value: s.database.Name() + "." + old}, {Key: "to", Value: s.database.Name() + "." + current}, {Key: "dropTarget", Value: false}}
		if err := s.checkMutation(); err != nil {
			return err
		}
		if err := s.client.Database("admin").RunCommand(ctx, command).Err(); err != nil {
			return fmt.Errorf("rename collection %s to %s: %w", old, current, err)
		}
		exists[old], exists[current] = false, true
	}
	if exists[ConversationEventsCollection] {
		if err := s.transferEvents(ctx); err != nil {
			return err
		}
	}
	if exists[ConversationsCollection] {
		if err := s.transferStates(ctx); err != nil {
			return err
		}
	}
	if exists[ConversationMessagesCollection] {
		// 7. Messages lose their expiry and its sweep mark.
		if err := s.rewriteInBatches(ctx, ConversationMessagesCollection,
			bson.M{"$or": bson.A{bson.M{"expires_at": bson.M{"$exists": true}}, bson.M{"unexpired": bson.M{"$exists": true}}}},
			bson.M{"$unset": bson.M{"expires_at": "", "unexpired": ""}}); err != nil {
			return err
		}
	}
	// 8. The owners' settings field.
	if installation[legacySettingsField] {
		if err := s.checkMutation(); err != nil {
			return err
		}
		if _, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation", legacySettingsField: bson.M{"$exists": true}},
			bson.M{"$rename": bson.M{legacySettingsField: conversationSettingsField}}); err != nil {
			return fmt.Errorf("rename the conversation settings field: %w", err)
		}
	}
	// 9. The index of the states that carried "pair"; its keys are built
	// again under the new name below.
	if exists[ConversationsCollection] {
		if err := s.dropIndexIfExists(ctx, ConversationsCollection, "pair_status"); err != nil {
			return err
		}
	}
	// 10. Within this budget, not Initialize's: the one check of the
	// carried-over documents against the current schema, its strict
	// validators, and the indexes of the current names. Initialize then
	// finds them in place and reads no history.
	if err := s.settleCarriedOver(ctx, exists); err != nil {
		return err
	}
	// 11. Done.
	if err := s.checkMutation(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if _, err := s.database.Collection(ConversationMessagesCollection).UpdateOne(ctx, bson.M{"_id": storageMarkerID, "transfer_completed_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"transfer_completed_at": now}}); err != nil {
		return fmt.Errorf("mark the conversation storage transfer completed: %w", err)
	}
	return nil
}

// transferEvents carries the events over: a validator that accepts both
// field names while they are rewritten, the old unique index dropped
// before (its key would collide), then pair_id renamed and the expiry
// removed in batches. The unique index of the new name is built once every
// event has it (settleCarriedOver).
func (s *Store) transferEvents(ctx context.Context) error {
	transitional := jsonSchema([]string{"seq", "type", "at"}, bson.M{
		"seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "type": bson.M{"bsonType": "string", "minLength": 1}, "at": bson.M{"bsonType": "date"},
	})
	if err := s.setValidator(ctx, ConversationEventsCollection, transitional); err != nil {
		return err
	}
	if err := s.dropIndexIfExists(ctx, ConversationEventsCollection, "pair_seq_unique"); err != nil {
		return err
	}
	return s.rewriteInBatches(ctx, ConversationEventsCollection,
		bson.M{"$or": bson.A{bson.M{"pair_id": bson.M{"$exists": true}}, bson.M{"expires_at": bson.M{"$exists": true}}}},
		mongo.Pipeline{
			{{Key: "$set", Value: bson.M{"conversation_id": bson.M{"$ifNull": bson.A{"$pair_id", "$conversation_id"}}}}},
			{{Key: "$unset", Value: bson.A{"pair_id", "expires_at"}}},
		})
}

// transferStates renames pair_id in every event of a state's outbox ($rename
// does not reach into arrays) and drops the message expiry fields.
func (s *Store) transferStates(ctx context.Context) error {
	renamed := bson.M{"$map": bson.M{"input": "$outbox", "as": "event", "in": bson.M{"$mergeObjects": bson.A{
		bson.M{"$arrayToObject": bson.M{"$filter": bson.M{"input": bson.M{"$objectToArray": "$$event"}, "cond": bson.M{"$ne": bson.A{"$$this.k", "pair_id"}}}}},
		bson.M{"conversation_id": bson.M{"$ifNull": bson.A{"$$event.pair_id", "$$event.conversation_id"}}},
	}}}}
	return s.rewriteInBatches(ctx, ConversationsCollection,
		bson.M{"$or": bson.A{bson.M{"outbox.pair_id": bson.M{"$exists": true}}, bson.M{"messages_expire_at": bson.M{"$exists": true}}, bson.M{"messages_expired": bson.M{"$exists": true}}}},
		mongo.Pipeline{
			{{Key: "$set", Value: bson.M{"outbox": bson.M{"$cond": bson.A{bson.M{"$isArray": "$outbox"}, renamed, "$outbox"}}}}},
			{{Key: "$unset", Value: bson.A{"messages_expire_at", "messages_expired"}}},
		})
}

// rewriteInBatches applies update to every document filter matches, a
// batch of IDs at a time, in _id order: each batch starts after the last
// one written, so no document is read twice. A rewritten document no
// longer matches, so an interrupted rewrite starts again where it stopped.
func (s *Store) rewriteInBatches(ctx context.Context, name string, filter bson.M, update any) error {
	collection := s.database.Collection(name)
	var last any
	for {
		batchFilter := filter
		if last != nil {
			batchFilter = bson.M{"$and": bson.A{filter, bson.M{"_id": bson.M{"$gt": last}}}}
		}
		cursor, err := collection.Find(ctx, batchFilter, options.Find().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(transferBatch))
		if err != nil {
			return fmt.Errorf("read %s to carry over: %w", name, err)
		}
		var rows []struct {
			ID any `bson:"_id"`
		}
		err = cursor.All(ctx, &rows)
		if err != nil {
			return fmt.Errorf("read %s to carry over: %w", name, err)
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make(bson.A, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if err := s.checkMutation(); err != nil {
			return err
		}
		if _, err := collection.UpdateMany(ctx, bson.M{"_id": bson.M{"$in": ids}}, update); err != nil {
			return fmt.Errorf("carry %s over: %w", name, err)
		}
		last = rows[len(rows)-1].ID
	}
}

// settleCarriedOver checks the carried-over collections once against their
// current validators, installs those (strict), and builds their indexes. A
// collection already validated by its current schema is not read again.
func (s *Store) settleCarriedOver(ctx context.Context, exists map[string]bool) error {
	validators := collectionValidators()
	current, err := s.currentValidators(ctx)
	if err != nil {
		return err
	}
	names := []string{}
	result := &IncompatibleStorageError{Collections: map[string]int64{}, SampleIDs: map[string][]string{}}
	for _, name := range []string{ConversationEventsCollection, ConversationsCollection, ConversationMessagesCollection} {
		if !exists[name] {
			continue
		}
		names = append(names, name)
		if current[name].enforces(validators[name]) {
			continue
		}
		if err := s.checkDocuments(ctx, name, validators[name], result); err != nil {
			return err
		}
	}
	if len(result.Collections) != 0 {
		return result
	}
	for _, name := range names {
		if err := s.setValidator(ctx, name, validators[name]); err != nil {
			return err
		}
	}
	if err := s.ensureIndexesOf(ctx, names); err != nil {
		return fmt.Errorf("index the carried-over conversations: %w", err)
	}
	return nil
}

// installationFields reports which settings fields the installation holds.
func (s *Store) installationFields(ctx context.Context) (map[string]bool, error) {
	var document bson.Raw
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"},
		options.FindOne().SetProjection(bson.M{legacySettingsField: 1, conversationSettingsField: 1})).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the installation for the conversation storage transfer: %w", err)
	}
	fields := map[string]bool{}
	for _, name := range []string{legacySettingsField, conversationSettingsField} {
		if _, err := document.LookupErr(name); err == nil {
			fields[name] = true
		}
	}
	return fields, nil
}

func (s *Store) storageMarker(ctx context.Context, collectionExists bool) (*storageMarker, error) {
	if !collectionExists {
		return nil, nil
	}
	var marker storageMarker
	err := s.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"_id": storageMarkerID}).Decode(&marker)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the conversation storage marker: %w", err)
	}
	return &marker, nil
}

// writeStorageMarker gives conversation_messages the validator that
// accepts the marker, then stores the marker once.
func (s *Store) writeStorageMarker(ctx context.Context, collectionExists bool) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if collectionExists {
		if err := s.setValidator(ctx, ConversationMessagesCollection, conversationMessageValidator()); err != nil {
			return err
		}
	} else {
		err := s.database.CreateCollection(ctx, ConversationMessagesCollection, options.CreateCollection().
			SetValidator(conversationMessageValidator()).SetValidationLevel("strict").SetValidationAction("error"))
		if err != nil && !isNamespaceExists(err) {
			return fmt.Errorf("create %s: %w", ConversationMessagesCollection, err)
		}
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ConversationMessagesCollection).UpdateOne(ctx, bson.M{"_id": storageMarkerID},
		bson.M{"$setOnInsert": bson.M{"kind": storageMarkerKind, "created_at": time.Now().UTC()}}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("write the conversation storage marker: %w", err)
	}
	return nil
}

func (s *Store) setValidator(ctx context.Context, name string, validator bson.M) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	command := bson.D{{Key: "collMod", Value: name}, {Key: "validator", Value: validator}, {Key: "validationLevel", Value: "strict"}, {Key: "validationAction", Value: "error"}}
	if err := s.database.RunCommand(ctx, command).Err(); err != nil {
		return fmt.Errorf("set the validator of %s: %w", name, err)
	}
	return nil
}

// dropIndexIfExists drops one index; a missing collection or index is
// already the wanted state (read first, so a repeated start logs no failed
// command).
func (s *Store) dropIndexIfExists(ctx context.Context, collection, index string) error {
	specs, err := s.database.Collection(collection).Indexes().ListSpecifications(ctx)
	var command mongo.CommandError
	if errors.As(err, &command) && (command.Code == 26 || command.Name == "NamespaceNotFound") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the indexes of %s: %w", collection, err)
	}
	if !slices.ContainsFunc(specs, func(spec mongo.IndexSpecification) bool { return spec.Name == index }) {
		return nil
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	if err := s.database.Collection(collection).Indexes().DropOne(ctx, index); err != nil {
		return fmt.Errorf("drop index %s of %s: %w", index, collection, err)
	}
	return nil
}
