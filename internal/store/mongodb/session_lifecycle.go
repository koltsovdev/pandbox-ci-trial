package mongodb

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func (s *Store) lifecycleCollection() *mongo.Collection {
	journal := true
	return s.database.Collection(SessionsCollection, options.Collection().
		SetWriteConcern(&writeconcern.WriteConcern{W: writeconcern.WCMajority, Journal: &journal}).
		SetReadPreference(readpref.Primary()))
}

func (s *Store) InsertSessionIntent(ctx context.Context, record session.Record, _ int) (session.LifecycleWriteOutcome, error) {
	_, outcome, err := s.InsertSessionIntentRecord(ctx, record, 0)
	return outcome, err
}

func (s *Store) InsertSessionIntentRecord(ctx context.Context, record session.Record, _ int) (session.Record, session.LifecycleWriteOutcome, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, "", err
	}
	// Resolve a retry before assigning a namespace slot. The original request
	// remains idempotent even when the owner's namespace is now full.
	existing, lookupErr := s.SessionByIdempotencyKey(ctx, record.IdempotencyKey)
	var reserved *session.CreationReservation
	if lookupErr == nil || errors.As(lookupErr, &reserved) {
		return existing, session.LifecycleConflict, nil
	}
	if !errors.Is(lookupErr, session.ErrNotFound) {
		return session.Record{}, "", lookupErr
	}
	if record.DisplayIdentity == nil || record.NamespaceSlot == nil {
		if err := s.assignSessionDisplayIdentity(ctx, &record); err != nil {
			return session.Record{}, "", err
		}
	}
	if err := s.checkMutation(); err != nil {
		return session.Record{}, "", err
	}
	var err error
	for attempt := 0; attempt <= session.MaxSandboxLimit; attempt++ {
		_, err = s.lifecycleCollection().InsertOne(ctx, record)
		if err == nil {
			break
		}
		accepted, readErr := s.SessionByIdempotencyKey(ctx, record.IdempotencyKey)
		if readErr == nil || errors.As(readErr, &reserved) {
			return accepted, session.LifecycleConflict, nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return session.Record{}, "", err
		}
		if !errors.Is(readErr, session.ErrNotFound) {
			return session.Record{}, "", readErr
		}
		if assignErr := s.assignSessionDisplayIdentity(ctx, &record); assignErr != nil {
			return session.Record{}, "", assignErr
		}
	}
	if err != nil {
		return session.Record{}, "", session.ErrDisplayIdentityContention
	}
	return record, session.LifecycleApplied, nil
}

func (s *Store) assignSessionDisplayIdentity(ctx context.Context, record *session.Record) error {
	saved, err := s.sandboxMaximum(ctx)
	if err != nil {
		return err
	}
	names, err := s.LoadSandboxNames(ctx, record.OwnerID)
	if err != nil {
		return err
	}
	cursor, err := s.lifecycleCollection().Find(ctx, occupiedSandboxes(record.OwnerID), options.Find().SetProjection(bson.M{"display_identity": 1, "namespace_slot": 1}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	occupied := []session.DisplayIdentity{}
	slots := map[int]bool{}
	for cursor.Next(ctx) {
		var value struct {
			DisplayIdentity *session.DisplayIdentity `bson:"display_identity"`
			NamespaceSlot   *int                     `bson:"namespace_slot"`
		}
		if err := cursor.Decode(&value); err != nil {
			return err
		}
		if value.DisplayIdentity != nil {
			occupied = append(occupied, *value.DisplayIdentity)
		}
		if value.NamespaceSlot != nil {
			slots[*value.NamespaceSlot] = true
		}
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	identity, slot, err := session.AssignDisplayIdentity(occupied, slots, saved.Maximum, names.Set, rand.IntN)
	if err != nil {
		return err
	}
	record.DisplayIdentity = &identity
	record.NamespaceSlot = &slot
	return nil
}

func (s *Store) RequestSessionDeletion(ctx context.Context, id, operationID string, opts session.DeleteOptions, now time.Time) (session.LifecycleWriteOutcome, error) {
	if err := s.checkMutation(); err != nil {
		return "", err
	}
	// Readiness and deletion compete on the same lifecycle revision. Fence
	// every write, including upgrades of a close already in progress.
	write := func(filter, update bson.M) (*mongo.UpdateResult, error) {
		if opts.CancelCreation {
			filter["first_work_ready_at"] = bson.M{"$exists": false}
			filter["lifecycle.project_preparation"] = bson.M{"$type": "object"}
		}
		return s.lifecycleCollection().UpdateOne(ctx, filter, update)
	}
	force := opts.Forced()
	allowed := bson.A{session.StateReady}
	if force {
		allowed = append(allowed, session.StateFailed, session.StateProvisioning, session.StateIncompatible)
	}
	// The state predicate is part of the same atomic write that publishes the
	// intent. A stale service read can therefore never authorize non-force
	// destruction of a failed workspace.
	stateAdmission := bson.A{bson.M{"status": bson.M{"$in": allowed}}}
	filter := bson.M{"_id": id, "lifecycle.delete": bson.M{"$exists": false}, "$and": bson.A{
		bson.M{"$or": stateAdmission},
		bson.M{"lifecycle.pending_delete": bson.M{"$exists": false}},
	}}
	update := bson.M{
		"$set": bson.M{
			"lifecycle.pending_delete":  session.DeleteIntent{OperationID: operationID, RequestedAt: now, Force: force, CheckID: opts.CheckID},
			"lifecycle.next_attempt_at": now,
			"updated_at":                now,
		},
		"$inc": bson.M{"lifecycle.revision": 1, "view_revision": 1},
	}
	result, err := write(filter, update)
	if err != nil {
		return "", err
	}
	if result.ModifiedCount == 1 || result.MatchedCount == 1 {
		return session.LifecycleApplied, nil
	}
	// A force retry may strengthen the same operation after the controller has
	// already promoted pending_delete into the active delete workflow. This is
	// monotonic and must not require waiting for a non-force inspection to be
	// rejected first.
	if force {
		// Close a failed creation using the cleanup already in progress.
		// Keep its operation identity and cursor, and fence any in-flight CAS.
		result, err = write(bson.M{
			"_id": id, "status": session.StateFailed, "cleanup_pending": true,
			"first_ready_at": bson.M{"$exists": false}, "lifecycle.pending_delete": bson.M{"$exists": false},
			"lifecycle.provision.operation_id": operationID,
			"lifecycle.delete.operation_id":    operationID,
			"lifecycle.delete.force":           true,
			"lifecycle.delete.requested_at":    bson.M{"$exists": false},
		}, bson.M{
			"$set": bson.M{"lifecycle.delete.requested_at": now, "lifecycle.next_attempt_at": now, "updated_at": now},
			"$inc": bson.M{"lifecycle.revision": 1, "view_revision": 1},
		})
		if err != nil {
			return "", err
		}
		if result.MatchedCount == 1 {
			return session.LifecycleApplied, nil
		}
		result, err = write(bson.M{
			"_id": id, "status": bson.M{"$in": allowed}, "lifecycle.delete": bson.M{"$exists": false},
			"lifecycle.pending_delete.operation_id": operationID,
			"lifecycle.pending_delete.force":        false,
		}, bson.M{
			"$set": bson.M{"lifecycle.pending_delete.force": true, "lifecycle.next_attempt_at": now, "updated_at": now},
			"$inc": bson.M{"lifecycle.revision": 1, "view_revision": 1},
		})
		if err != nil {
			return "", err
		}
		if result.ModifiedCount == 1 || result.MatchedCount == 1 {
			return session.LifecycleApplied, nil
		}
		result, err = write(bson.M{
			"_id": id, "status": bson.M{"$ne": session.StateDeleted},
			"lifecycle.delete.operation_id": operationID,
			"lifecycle.delete.force":        false,
		}, bson.M{
			"$set": bson.M{"lifecycle.delete.force": true, "lifecycle.next_attempt_at": now, "updated_at": now},
			"$inc": bson.M{"lifecycle.revision": 1, "view_revision": 1},
		})
		if err != nil {
			return "", err
		}
		if result.ModifiedCount == 1 || result.MatchedCount == 1 {
			return session.LifecycleApplied, nil
		}
	}
	var current session.Record
	projection := bson.M{"status": 1}
	if opts.CancelCreation {
		projection["first_work_ready_at"] = 1
		projection["lifecycle.project_preparation.state"] = 1
	}
	loadErr := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(projection)).Decode(&current)
	if errors.Is(loadErr, mongo.ErrNoDocuments) {
		return session.LifecycleNotFound, nil
	}
	if loadErr != nil {
		return "", loadErr
	}
	if opts.CancelCreation && current.Status != session.StateDeleted && (current.FirstWorkReadyAt != nil || current.Lifecycle.ProjectPreparation == nil) {
		return "", session.ErrCreationAlreadyReady
	}
	if !force && (current.Status == session.StateFailed || current.Status == session.StateIncompatible) {
		return session.LifecycleForceRequired, nil
	}
	return session.LifecycleConflict, nil
}

func (s *Store) RequestServiceRetry(ctx context.Context, ownerID, id, serviceID string, generation int64, now time.Time) (session.Record, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, err
	}
	const steps = "lifecycle.provision.spec.service_steps"
	// Match the current service and sandbox state atomically. Observation and
	// project preparation can advance the lifecycle revision while these
	// preconditions still hold. Fence any controller write already in flight.
	filter := bson.M{
		"_id": id, "owner_id": ownerID, "status": session.StateReady,
		"lifecycle.schema_version": session.LifecycleSchemaVersion, "lifecycle.owner_generation": generation,
		"lifecycle.pending_delete": nil, "lifecycle.delete": nil,
		steps: bson.M{"$elemMatch": bson.M{"id": serviceID, "health": "degraded"}},
	}
	update := bson.M{
		"$set": bson.M{
			steps + ".$.health": "recovering", "lifecycle.next_attempt_at": now, "updated_at": now,
		},
		"$unset": bson.M{steps + ".$.health_failures": "", "lifecycle.retry": ""},
		"$inc":   bson.M{"lifecycle.revision": 1, "view_revision": 1},
	}
	var record session.Record
	err := s.lifecycleCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = s.lifecycleCollection().FindOne(ctx, bson.M{"_id": id, "owner_id": ownerID}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
		if errors.Is(err, mongo.ErrNoDocuments) {
			return session.Record{}, session.ErrNotFound
		}
		if err == nil {
			return session.Record{}, session.ErrInvalidInput
		}
	}
	return record, err
}

func (s *Store) ClaimSessionLifecycle(ctx context.Context, id string, expectedRevision, generation int64, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, "", err
	}
	filter := bson.M{"_id": id, "lifecycle.schema_version": session.LifecycleSchemaVersion, "lifecycle.revision": expectedRevision,
		"lifecycle.owner_generation": bson.M{"$lte": generation}}
	update := bson.M{"$set": bson.M{"lifecycle.owner_generation": generation, "updated_at": now}, "$inc": bson.M{"lifecycle.revision": 1, "view_revision": 1}}
	var record session.Record
	err := s.lifecycleCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		outcome, missErr := s.lifecycleMiss(ctx, id)
		return session.Record{}, outcome, missErr
	}
	if err != nil {
		var accepted session.Record
		readErr := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": id, "lifecycle.revision": expectedRevision + 1, "lifecycle.owner_generation": generation}).Decode(&accepted)
		if readErr == nil {
			return accepted, session.LifecycleApplied, nil
		}
		return session.Record{}, "", err
	}
	return record, session.LifecycleApplied, nil
}

func (s *Store) CommitSessionLifecycle(ctx context.Context, id string, expectedRevision, generation int64, operationID string, patch session.LifecyclePatch, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if err := s.checkMutation(); err != nil {
		return session.Record{}, "", err
	}
	filter := bson.M{"_id": id, "lifecycle.schema_version": session.LifecycleSchemaVersion, "lifecycle.revision": expectedRevision, "lifecycle.owner_generation": generation}
	if operationID != "" {
		filter["$or"] = bson.A{bson.M{"lifecycle.provision.operation_id": operationID}, bson.M{"lifecycle.pending_delete.operation_id": operationID}, bson.M{"lifecycle.delete.operation_id": operationID}}
	}
	patch.Lifecycle.Revision = expectedRevision + 1
	patch.Lifecycle.OwnerGeneration = generation
	set := bson.M{"lifecycle": patch.Lifecycle, "updated_at": now}
	if patch.Status != nil {
		set["status"] = *patch.Status
	}
	if patch.ContainerID != nil {
		set["container_id"] = *patch.ContainerID
	}
	if patch.Failure != nil {
		set["failure"] = *patch.Failure
	}
	if patch.CleanupPending != nil {
		set["cleanup_pending"] = *patch.CleanupPending
	}
	if patch.RuntimeProtocol != nil {
		set["runtime_protocol"] = *patch.RuntimeProtocol
	}
	if patch.RuntimeContract != nil {
		set["runtime_contract"] = *patch.RuntimeContract
	}
	if patch.RuntimeIncarnation != nil {
		set["runtime_incarnation"] = *patch.RuntimeIncarnation
	}
	if patch.RuntimeProfile != nil {
		set["runtime_profile"] = *patch.RuntimeProfile
	}
	if patch.RuntimeReachable != nil {
		set["runtime_reachable"] = *patch.RuntimeReachable
	}
	if patch.SandboxImage != nil {
		set["sandbox_image"] = *patch.SandboxImage
	}
	if patch.Tools != nil {
		set["tools"] = *patch.Tools
	}
	if patch.FirstReadyAt != nil {
		set["first_ready_at"] = *patch.FirstReadyAt
	}
	if patch.FirstWorkReadyAt != nil {
		set["first_work_ready_at"] = *patch.FirstWorkReadyAt
	}
	if patch.RepositoryPath != nil && *patch.RepositoryPath != "" {
		set["repository_path"] = *patch.RepositoryPath
	}
	update := bson.M{"$set": set, "$inc": bson.M{"view_revision": 1}}
	if patch.ReleaseNamespace {
		update["$unset"] = bson.M{"namespace_slot": ""}
	}
	var record session.Record
	err := s.lifecycleCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		outcome, missErr := s.lifecycleMiss(ctx, id)
		return session.Record{}, outcome, missErr
	}
	if err != nil {
		var accepted session.Record
		readErr := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": id, "lifecycle.revision": expectedRevision + 1, "lifecycle.owner_generation": generation}).Decode(&accepted)
		if readErr == nil && samePersistedPatch(accepted, patch) {
			return accepted, session.LifecycleApplied, nil
		}
		return session.Record{}, "", err
	}
	return record, session.LifecycleApplied, nil
}

func (s *Store) ListDueSessionIDs(ctx context.Context, due time.Time, after session.LifecycleCursor, limit int) ([]session.DueSession, error) {
	if limit < 1 {
		return nil, session.ErrInvalidInput
	}
	filter := bson.M{"lifecycle.schema_version": session.LifecycleSchemaVersion, "lifecycle.next_attempt_at": bson.M{"$lte": due}}
	if !after.NextAttemptAt.IsZero() {
		filter["$or"] = bson.A{
			bson.M{"lifecycle.next_attempt_at": bson.M{"$gt": after.NextAttemptAt, "$lte": due}},
			bson.M{"lifecycle.next_attempt_at": after.NextAttemptAt, "_id": bson.M{"$gt": after.ID}},
		}
	}
	cursor, err := s.database.Collection(SessionsCollection, options.Collection().SetReadPreference(readpref.Primary())).Find(ctx, filter,
		options.Find().SetProjection(bson.M{"_id": 1, "lifecycle.next_attempt_at": 1}).SetSort(bson.D{{Key: "lifecycle.next_attempt_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var rows []struct {
		ID        string `bson:"_id"`
		Lifecycle struct {
			NextAttemptAt time.Time `bson:"next_attempt_at"`
		} `bson:"lifecycle"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	ids := make([]session.DueSession, len(rows))
	for i := range rows {
		ids[i] = session.DueSession{ID: rows[i].ID, NextAttemptAt: rows[i].Lifecycle.NextAttemptAt}
	}
	return ids, nil
}

func (s *Store) lifecycleMiss(ctx context.Context, id string) (session.LifecycleWriteOutcome, error) {
	err := s.database.Collection(SessionsCollection, options.Collection().SetReadPreference(readpref.Primary())).FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return session.LifecycleNotFound, nil
	}
	if err != nil {
		return "", err
	}
	return session.LifecycleConflict, nil
}

func samePersistedLifecycle(actual, expected session.Lifecycle) bool {
	encoded, err := bson.Marshal(expected)
	if err != nil {
		return false
	}
	var persisted session.Lifecycle
	if bson.Unmarshal(encoded, &persisted) != nil {
		return false
	}
	return reflect.DeepEqual(actual, persisted)
}

func samePersistedPatch(actual session.Record, patch session.LifecyclePatch) bool {
	return samePersistedLifecycle(actual.Lifecycle, patch.Lifecycle) &&
		(patch.Status == nil || actual.Status == *patch.Status) &&
		(patch.ContainerID == nil || actual.ContainerID == *patch.ContainerID) &&
		(patch.Failure == nil || actual.Failure == *patch.Failure) &&
		(patch.CleanupPending == nil || actual.CleanupPending == *patch.CleanupPending) &&
		(patch.RuntimeProtocol == nil || actual.RuntimeProtocol == *patch.RuntimeProtocol) &&
		(patch.RuntimeContract == nil || actual.RuntimeContract == *patch.RuntimeContract) &&
		(patch.RuntimeIncarnation == nil || actual.RuntimeIncarnation == *patch.RuntimeIncarnation) &&
		(patch.RuntimeProfile == nil || reflect.DeepEqual(actual.RuntimeProfile, *patch.RuntimeProfile)) &&
		(patch.RuntimeReachable == nil || actual.RuntimeReachable == *patch.RuntimeReachable) &&
		(patch.SandboxImage == nil || actual.SandboxImage == *patch.SandboxImage) &&
		(patch.Tools == nil || samePersistedValue(actual.Tools, *patch.Tools)) &&
		(patch.FirstReadyAt == nil || (actual.FirstReadyAt != nil && actual.FirstReadyAt.Equal(patch.FirstReadyAt.Truncate(time.Millisecond)))) &&
		(patch.FirstWorkReadyAt == nil || (actual.FirstWorkReadyAt != nil && actual.FirstWorkReadyAt.Equal(patch.FirstWorkReadyAt.Truncate(time.Millisecond)))) &&
		(patch.RepositoryPath == nil || *patch.RepositoryPath == "" || actual.RepositoryPath == *patch.RepositoryPath) &&
		(!patch.ReleaseNamespace || actual.NamespaceSlot == nil)
}
func samePersistedValue(actual, expected any) bool {
	a, aErr := bson.Marshal(bson.M{"value": actual})
	b, bErr := bson.Marshal(bson.M{"value": expected})
	return aErr == nil && bErr == nil && string(a) == string(b)
}

// LatestWorkspaceActivity includes completed processes. Close inspection commands
// run directly in the runtime and never create execution records.
func (s *Store) LatestWorkspaceActivity(ctx context.Context, owner, id string) (activity session.WorkspaceActivity, err error) {
	latest := func(collection string) (string, error) {
		var row struct {
			ID string `bson:"_id"`
		}
		err := s.database.Collection(collection).FindOne(ctx, bson.M{"session_id": id, "owner_id": owner},
			options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).SetProjection(bson.M{"_id": 1})).Decode(&row)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return "", nil
		}
		return row.ID, err
	}
	if activity.Execution, err = latest(ExecutionsCollection); err != nil {
		return
	}
	if activity.Terminal, err = latest(TerminalsCollection); err != nil {
		return
	}
	// A command or terminal already open at the first check may finish
	// without changing the newest ID. Sleeping participants are expected.
	err = s.database.Collection(ExecutionsCollection).Distinct(ctx, "_id", bson.M{
		"session_id": id, "owner_id": owner, "live_input": bson.M{"$ne": true},
		"status": bson.M{"$in": bson.A{execution.StateQueued, execution.StateDispatching, execution.StateRunning, execution.StateRetryWaiting, execution.StateCanceling}},
	}).Decode(&activity.OpenExecutions)
	if err != nil {
		return
	}
	err = s.database.Collection(TerminalsCollection).Distinct(ctx, "_id", bson.M{
		"session_id": id, "owner_id": owner, "state": bson.M{"$in": bson.A{terminal.StateStarting, terminal.StateRunning, terminal.StateStopping}},
	}).Decode(&activity.OpenTerminals)
	return
}
