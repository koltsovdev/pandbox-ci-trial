package mongodb

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Reservations share the unique idempotency key and the existing strict
// validator. A document ID cannot be mistaken for a string sandbox ID, even
// by an older reader. No slot, runnable lifecycle or history is allocated.
func creationReservation(id bson.ObjectID, owner, key, fingerprint string, created bson.DateTime) bson.M {
	return bson.M{
		"_id": bson.M{"reservation": id}, "creation_reservation": int32(1),
		"owner_id": owner, "idempotency_key": key, "request_fingerprint": fingerprint,
		"created_at": created, "updated_at": created, "status": string(session.StateDeleted),
		"capabilities": bson.A{}, "sandbox_image": "not-admitted",
		"lifecycle": bson.M{
			"schema_version": int32(session.LifecycleSchemaVersion), "revision": int32(1), "owner_generation": int32(0),
			"provision": bson.M{"step": string(session.StepComplete), "operation_id": "not-admitted", "spec": bson.M{}},
		},
	}
}

var errInvalidCreation = errors.New("invalid session creation receipt")

func decodeCreation(raw bson.Raw, key string) (session.Record, error) {
	savedKey, _ := raw.Lookup("idempotency_key").StringValueOK()
	owner, _ := raw.Lookup("owner_id").StringValueOK()
	fingerprint, _ := raw.Lookup("request_fingerprint").StringValueOK()
	if savedKey != key || key == "" || owner == "" || len(fingerprint) != 64 {
		return session.Record{}, errInvalidCreation
	}
	if _, err := hex.DecodeString(fingerprint); err != nil {
		return session.Record{}, errInvalidCreation
	}
	if raw.Lookup("creation_reservation").Type != 0 {
		id, validID := raw.Lookup("_id", "reservation").ObjectIDOK()
		created, validTime := raw.Lookup("created_at").DateTimeOK()
		var doc bson.M
		decoder := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
		decoder.DefaultDocumentM()
		if !validID || id.IsZero() || !validTime || decoder.Decode(&doc) != nil ||
			!reflect.DeepEqual(doc, creationReservation(id, owner, key, fingerprint, bson.DateTime(created))) {
			return session.Record{}, errInvalidCreation
		}
		return session.Record{}, &session.CreationReservation{OwnerID: owner, RequestFingerprint: fingerprint}
	}
	id, _ := raw.Lookup("_id").StringValueOK()
	var record session.Record
	if strings.TrimSpace(id) == "" || bson.Unmarshal(raw, &record) != nil || record.ID != id || !record.Status.Valid() ||
		record.Lifecycle.SchemaVersion != session.LifecycleSchemaVersion || !record.Lifecycle.Provision.Step.Valid() || record.Lifecycle.Provision.OperationID == "" {
		return session.Record{}, errInvalidCreation
	}
	return record, nil
}

func (s *Store) SessionByIdempotencyKey(ctx context.Context, key string) (session.Record, error) {
	raw, err := s.lifecycleCollection().FindOne(ctx, bson.M{"idempotency_key": key}).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return session.Record{}, session.ErrNotFound
	}
	if err != nil {
		return session.Record{}, err
	}
	return decodeCreation(raw, key)
}

// ResolveSessionCreation never infers non-admission from a read or a duplicate
// key error. Every answer crosses the majority+journal write barrier, including
// retries of a write whose acknowledgement was lost. Only insertion can modify
// the document. A concurrent create and this upsert compete on the same index.
func (s *Store) ResolveSessionCreation(ctx context.Context, owner, key, fingerprint string) (session.Record, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, err
	}
	marker := creationReservation(bson.NewObjectID(), owner, key, fingerprint, bson.NewDateTimeFromTime(time.Now()))
	result := s.lifecycleCollection().FindOneAndUpdate(ctx, bson.M{"idempotency_key": key},
		bson.M{"$setOnInsert": marker}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After))
	return confirmedCreation(result, key)
}

func confirmedCreation(result *mongo.SingleResult, key string) (session.Record, error) {
	// The driver may provide a document alongside a write concern error.
	raw, err := result.Raw()
	if err != nil {
		return session.Record{}, err
	}
	if !result.Acknowledged {
		return session.Record{}, errors.New("unacknowledged session creation resolution")
	}
	return decodeCreation(raw, key)
}
