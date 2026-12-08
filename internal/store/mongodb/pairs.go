package mongodb

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	// ConversationsCollection holds the conversation states,
	// ConversationEventsCollection their events (one document per event).
	ConversationsCollection      = "conversations"
	ConversationEventsCollection = "conversation_events"
	// ConversationMessagesCollection holds message payloads (immutable, by a
	// random reference) and archived outcomes of conversations.
	ConversationMessagesCollection = "conversation_messages"
	// conversationSettingsField is the installation field of the owners'
	// conversation settings.
	conversationSettingsField = "conversation_settings"
)

type conversationEventDocument struct {
	ID                 string `bson:"_id"`
	conversation.Event `bson:",inline"`
}

// openSessionIndex makes one open conversation per sandbox atomic
// (conversation.Conversation.OpenSession).
const openSessionIndex = "open_session_unique"
const launchSessionIndex = "launch_session_unique"

func (s *Store) InsertConversation(ctx context.Context, p conversation.Conversation) (bool, error) {
	unlock := s.lockRecap(p.SessionID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	_, err := s.database.Collection(ConversationsCollection).InsertOne(ctx, p)
	if mongo.IsDuplicateKeyError(err) {
		if strings.Contains(err.Error(), openSessionIndex) || strings.Contains(err.Error(), launchSessionIndex) {
			return false, conversation.ErrSandboxBusy
		}
		return false, nil
	}
	return err == nil, err
}

// OpenConversationOn reports an open conversation on the sandbox by its
// status, so also one stored before open_session.
func (s *Store) OpenConversationOn(ctx context.Context, sessionID string) (bool, error) {
	// Any status but an end holds the sandbox: one this release does not
	// know is never taken as free.
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"session_id": sessionID,
		"status": bson.M{"$nin": bson.A{string(conversation.StatusStopped), string(conversation.StatusFailed)}}},
		options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

// OpenConversationIDOn returns the ID of one open conversation of the
// owner's sandbox, by its status like OpenConversationOn (also one stored
// before open_session), "" when there is none (a sandbox close
// stops it first). One document, by the session_status index.
func (s *Store) OpenConversationIDOn(ctx context.Context, ownerID, sessionID string) (string, error) {
	var found struct {
		ID string `bson:"_id"`
	}
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, openConversationFilter(ownerID, sessionID),
		options.FindOne().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "_id", Value: 1}})).Decode(&found)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", nil
	}
	return found.ID, err
}

func openConversationFilter(ownerID, sessionID string) bson.M {
	return bson.M{"session_id": sessionID, "owner_id": ownerID,
		"status": bson.M{"$nin": bson.A{conversation.StatusStopped, conversation.StatusFailed}}}
}

func (s *Store) ConversationByID(ctx context.Context, id string) (conversation.Conversation, error) {
	var p conversation.Conversation
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return p, err
}

func (s *Store) ChatFileDeliveryOpen(ctx context.Context, ownerID, id string) (bool, error) {
	filter := bson.M{"_id": id, "owner_id": ownerID,
		"status":      bson.M{"$nin": bson.A{conversation.StatusStopped, conversation.StatusFailed}},
		"stop_status": bson.M{"$in": bson.A{"", nil}}}
	result := s.database.Collection(ConversationsCollection).FindOne(ctx, filter,
		options.FindOne().SetProjection(bson.M{"_id": 1}))
	err := result.Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) ConversationByIdempotencyKey(ctx context.Context, owner, key string) (conversation.Conversation, error) {
	var p conversation.Conversation
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"owner_id": owner, "idempotency_key": key}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return p, err
}

func (s *Store) ReplaceConversation(ctx context.Context, p conversation.Conversation) (bool, error) {
	unlock := s.lockRecap(p.SessionID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(ConversationsCollection).ReplaceOne(ctx, bson.M{"_id": p.ID, "revision": p.Revision - 1}, p)
	if err != nil {
		return false, err
	}
	return result.MatchedCount == 1, nil
}

// ListOpenConversations lists the conversations a Manager runs after a
// restart: those not settled (conversation.Settled): open ones, and ended
// ones whose state still lists events, message or operation outcomes, a
// recent configuration or subagent links not stored yet.
func (s *Store) ListOpenConversations(ctx context.Context) ([]conversation.Conversation, error) {
	cursor, err := s.database.Collection(ConversationsCollection).Find(ctx, bson.M{"$or": bson.A{
		bson.M{"status": bson.M{"$in": bson.A{string(conversation.StatusProvisioning), string(conversation.StatusActive)}}},
		bson.M{"outbox.0": bson.M{"$exists": true}},
		bson.M{"finished.0": bson.M{"$exists": true}},
		bson.M{"finished_operations.0": bson.M{"$exists": true}},
		bson.M{"agents.pending_links.0": bson.M{"$exists": true}},
		bson.M{"configuration": bson.M{"$exists": true}, "succeeded_at": bson.M{"$exists": true}, "configuration_recorded": bson.M{"$ne": true}},
	}})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	pairs := []conversation.Conversation{}
	err = cursor.All(ctx, &pairs)
	return pairs, err
}

// InsertConversationEvent stores an event; ErrEventEvicted when the
// history limit removed its sequence already (history_events.go).
func (s *Store) InsertConversationEvent(ctx context.Context, event conversation.Event) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	return s.insertEventAboveFloor(ctx, event)
}

// ConversationEventsAfter reads the events after a sequence, bounded by
// count and bytes, above the conversation's floor.
func (s *Store) ConversationEventsAfter(ctx context.Context, id string, after uint64, limit int) ([]conversation.Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.eventsAfter(ctx, id, after, limit)
}

// messageDocument is one document of conversation_messages: a payload
// ("<conversation>/<message>/<ref>") or an outcome ("<conversation>/<message>").
type messageDocument struct {
	ID   string `bson:"_id"`
	Kind string `bson:"kind"`
	// Payload fields (kind payload).
	conversation.MessagePayload `bson:",inline"`
}

type outcomeDocument struct {
	ID                   string `bson:"_id"`
	Kind                 string `bson:"kind"`
	conversation.Message `bson:",inline"`
}

// operationDocument is an operation's command ("<conversation>/op/<id>"),
// operationOutcomeDocument its archived outcome ("…/outcome"): kinds of
// conversation_messages, so operation keys share the message key space.
type operationDocument struct {
	ID                            string `bson:"_id"`
	Kind                          string `bson:"kind"`
	conversation.OperationCommand `bson:",inline"`
}

type operationOutcomeDocument struct {
	ID                     string `bson:"_id"`
	Kind                   string `bson:"kind"`
	conversation.Operation `bson:",inline"`
}

const (
	messagePayloadKind   = "payload"
	messageOutcomeKind   = "outcome"
	operationCommandKind = "operation"
	operationOutcomeKind = "operation_outcome"
)

func operationDocumentID(conversationID, operationID string) string {
	return conversationID + "/op/" + operationID
}

func (s *Store) InsertMessagePayload(ctx context.Context, p conversation.MessagePayload) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	document := messageDocument{ID: p.ConversationID + "/" + p.MessageID + "/" + p.Ref, Kind: messagePayloadKind, MessagePayload: p}
	_, err := s.database.Collection(ConversationMessagesCollection).InsertOne(ctx, document)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) MessagePayload(ctx context.Context, conversationID, messageID, ref string) (conversation.MessagePayload, error) {
	var document messageDocument
	err := s.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"_id": conversationID + "/" + messageID + "/" + ref, "kind": messagePayloadKind}).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return document.MessagePayload, err
}

// CommandByKey reads what an idempotency key names: the payload of the
// message its request created or the command of its operation (the unique
// key index holds at most one of them).
func (s *Store) CommandByKey(ctx context.Context, conversationID, key string) (conversation.Command, error) {
	var document bson.Raw
	err := s.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"conversation_id": conversationID, "idempotency_key": key,
		"kind": bson.M{"$in": bson.A{messagePayloadKind, operationCommandKind}}}).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return conversation.Command{}, conversation.ErrNotFound
	}
	if err != nil {
		return conversation.Command{}, err
	}
	kind, _ := document.Lookup("kind").StringValueOK()
	if kind == operationCommandKind {
		var operation operationDocument
		if err := bson.Unmarshal(document, &operation); err != nil {
			return conversation.Command{}, err
		}
		return conversation.Command{Operation: &operation.OperationCommand}, nil
	}
	var payload messageDocument
	if err := bson.Unmarshal(document, &payload); err != nil {
		return conversation.Command{}, err
	}
	return conversation.Command{Payload: &payload.MessagePayload}, nil
}

// InsertOperationCommand stores an operation's command before the save
// that accepts it: false when its key names a stored message or operation
// (the unique key index), or its ID is stored.
func (s *Store) InsertOperationCommand(ctx context.Context, c conversation.OperationCommand) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	document := operationDocument{ID: operationDocumentID(c.ConversationID, c.OperationID), Kind: operationCommandKind, OperationCommand: c}
	_, err := s.database.Collection(ConversationMessagesCollection).InsertOne(ctx, document)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	return err == nil, err
}

// InsertOperationOutcome stores a finished operation once, like
// InsertMessageOutcome: a different repeat is ErrConflict.
func (s *Store) InsertOperationOutcome(ctx context.Context, o conversation.Operation) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	document := operationOutcomeDocument{ID: operationDocumentID(o.ConversationID, o.ID) + "/outcome", Kind: operationOutcomeKind, Operation: o}
	_, err := s.database.Collection(ConversationMessagesCollection).InsertOne(ctx, document)
	if !mongo.IsDuplicateKeyError(err) {
		return err
	}
	stored, err := s.OperationOutcome(ctx, o.ConversationID, o.ID)
	if err != nil {
		return err
	}
	if !conversation.SameOperationOutcome(stored, o) {
		return conversation.ErrConflict
	}
	return nil
}

func (s *Store) OperationOutcome(ctx context.Context, conversationID, operationID string) (conversation.Operation, error) {
	var document operationOutcomeDocument
	err := s.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"_id": operationDocumentID(conversationID, operationID) + "/outcome", "kind": operationOutcomeKind}).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return document.Operation, err
}

// InsertMessageOutcome stores a finished message once. The outcome of a
// message never changes: a repeated insert compares the stored one and
// answers ErrConflict when it differs, so a different outcome is never
// taken as archived.
func (s *Store) InsertMessageOutcome(ctx context.Context, message conversation.Message) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	document := outcomeDocument{ID: message.ConversationID + "/" + message.ID, Kind: messageOutcomeKind, Message: message}
	_, err := s.database.Collection(ConversationMessagesCollection).InsertOne(ctx, document)
	if !mongo.IsDuplicateKeyError(err) {
		return err
	}
	stored, err := s.MessageOutcome(ctx, message.ConversationID, message.ID)
	if err != nil {
		return err
	}
	if !conversation.SameOutcome(stored, message) {
		return conversation.ErrConflict
	}
	return nil
}

func (s *Store) MessageOutcome(ctx context.Context, conversationID, messageID string) (conversation.Message, error) {
	var document outcomeDocument
	err := s.database.Collection(ConversationMessagesCollection).FindOne(ctx, bson.M{"_id": conversationID + "/" + messageID, "kind": messageOutcomeKind}).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = conversation.ErrNotFound
	}
	return document.Message, err
}

// conversationMessageValidator: a message document names its conversation
// and message, an operation document its conversation and operation. The
// storage marker (transfer.go) names neither: a release before the
// transfer refuses to start on a base that holds it.
func conversationMessageValidator() bson.M {
	schema := jsonSchema([]string{"kind"}, bson.M{
		"kind":            bson.M{"enum": bson.A{messagePayloadKind, messageOutcomeKind, operationCommandKind, operationOutcomeKind, storageMarkerKind}},
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1}, "message_id": bson.M{"bsonType": "string", "minLength": 1},
		"operation_id": bson.M{"bsonType": "string", "minLength": 1},
	})
	schema["$jsonSchema"].(bson.M)["anyOf"] = bson.A{
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{messagePayloadKind, messageOutcomeKind}}}, "required": bson.A{"conversation_id", "message_id"}},
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{operationCommandKind, operationOutcomeKind}}}, "required": bson.A{"conversation_id", "operation_id"}},
		bson.M{"properties": bson.M{"kind": bson.M{"enum": bson.A{storageMarkerKind}}, "_id": bson.M{"enum": bson.A{storageMarkerID}}}},
	}
	return schema
}

func pairSettingsKey(owner string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(owner))) }

func conversationValidator() bson.M {
	return jsonSchema([]string{"owner_id", "idempotency_key", "fingerprint", "session_id", "status", "agents", "event_seq", "revision", "created_at", "updated_at", "activity_at"}, bson.M{
		"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "idempotency_key": bson.M{"bsonType": "string", "minLength": 1},
		"fingerprint": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64}, "session_id": bson.M{"bsonType": "string", "minLength": 1},
		"status": bson.M{"enum": bson.A{string(conversation.StatusProvisioning), string(conversation.StatusActive), string(conversation.StatusStopped), string(conversation.StatusFailed)}},
		// A conversation has one participant, or two in a pair.
		"agents":    bson.M{"bsonType": "array", "minItems": 1, "maxItems": 2},
		"event_seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
		"created_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"}, "activity_at": bson.M{"bsonType": "date"},
		"mattermost_origin": mattermostOriginSchema(),
	})
}

func conversationEventValidator() bson.M {
	return jsonSchema([]string{"conversation_id", "seq", "type", "at"}, bson.M{
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1}, "seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
		"type": bson.M{"bsonType": "string", "minLength": 1}, "at": bson.M{"bsonType": "date"}, "full": bson.M{"bsonType": "bool"},
	})
}
