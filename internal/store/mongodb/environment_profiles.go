package mongodb

import (
	"context"
	"errors"

	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const defaultProfileOwner = "system"

func (s *Store) profileCollection() *mongo.Collection {
	return s.database.Collection(EnvironmentProfilesCollection)
}

func (s *Store) bootstrapDefaultEnvironmentProfile(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	now := time.Now().UTC()
	profile := environment.Profile{ID: environment.DefaultProfileID, OwnerID: defaultProfileOwner, Active: true, Name: "Default", Revision: 1, Definition: environment.DefaultDefinition(), Status: "preparing", CreatedAt: now, UpdatedAt: now}
	_, err := s.profileCollection().UpdateOne(ctx, bson.M{"_id": profile.ID}, bson.M{"$setOnInsert": profile}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return err
	}
	// Default is system-owned and immutable to users. Upgrade its recipe once,
	// through the same verified edit as user profiles; existing sessions retain
	// their frozen environment and workspace.
	var current environment.Profile
	if err := s.profileCollection().FindOne(ctx, bson.M{"_id": profile.ID, "owner_id": defaultProfileOwner}).Decode(&current); err != nil {
		return err
	}
	// The newest Default component marks the upgrade as already requested: the
	// target (pending candidate or live definition) carries it, so a restart
	// does not restart an upgrade whose candidate is still being verified.
	if slices.ContainsFunc(current.TargetDefinition().Tools, func(tool environment.ToolChoice) bool { return tool.ID == "python" }) {
		return nil
	}
	// A concurrent Manager that applied the same upgrade wins the revision CAS.
	filter := bson.M{"_id": profile.ID, "owner_id": defaultProfileOwner, "revision": current.Revision}
	fencePublication(filter, current)
	_, err = s.profileCollection().UpdateOne(ctx, filter, definitionEdit(current, profile.Definition, now))
	return err
}

// editTarget names the field a saved definition replaces and whether that
// restarts preparation. Components equal to the pending or the live definition
// change only presentation (name, order) and never touch the candidate. Other
// components become the pending candidate while a verified release serves the
// live definition, or replace a definition that has no verified release yet.
func editTarget(current environment.Profile, definition environment.Definition) (field string, restart bool) {
	components := definition.PublicationDefinition()
	switch {
	case current.PendingDefinition != nil && current.PendingDefinition.PublicationDefinition() == components:
		return "pending_definition", false
	case current.Definition.PublicationDefinition() == components:
		return "definition", false
	case current.PublishedComposition() != nil || current.Ready != nil && current.PublishedDefinition == current.Definition.PublicationDefinition():
		return "pending_definition", true
	default:
		return "definition", true
	}
}

// preparationFields belong to the target being prepared; a new target clears them.
var preparationFields = []string{"desired", "frozen_input", "unit_desired", "work", "retry_identity", "retry_catalog_generations", "retry_work_fence", "retry_artifact_generation", "retry_fingerprint", "preparation_requested_at", "preparation_retry_at", "preparation_failure"}

func restartPreparation(set, unset bson.M) {
	set["status"], set["failure"], set["retry_requested"] = "preparing", "", false
	for _, field := range preparationFields {
		unset[field] = ""
	}
}

func profileUpdate(set, unset bson.M) bson.M {
	update := bson.M{"$set": set, "$inc": bson.M{"revision": 1}}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	return update
}

// definitionEdit is the one update for a saved definition, shared by user
// edits and the Default upgrade.
func definitionEdit(current environment.Profile, definition environment.Definition, now time.Time) bson.M {
	set, unset := bson.M{"updated_at": now.UTC()}, bson.M{}
	field, restart := editTarget(current, definition)
	set[field] = definition
	if restart {
		restartPreparation(set, unset)
		if current.ID != environment.DefaultProfileID {
			set["preparation_requested_at"] = now.UTC()
			delete(unset, "preparation_requested_at")
		}
		if field == "definition" {
			unset["pending_definition"] = ""
		}
	}
	return profileUpdate(set, unset)
}

// fencePublication binds an edit to the publication state editTarget read. A
// first publication does not advance revision, so revision alone would let an
// in-place edit overwrite the definition that was just verified.
func fencePublication(filter bson.M, current environment.Profile) {
	filter["published_definition"] = current.PublishedDefinition
	if current.PublishedDefinition == "" {
		filter["published_definition"] = bson.M{"$exists": false}
	}
	if current.UnitReady == nil {
		filter["unit_ready"] = bson.M{"$exists": false}
	} else {
		filter["unit_ready.resolved_at"] = current.UnitReady.ResolvedAt
		filter["unit_ready.environment_fingerprint"] = current.UnitReady.EnvironmentFingerprint
	}
}

func (s *Store) CreateEnvironmentProfile(ctx context.Context, profile environment.Profile) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if profile.ID == "" || profile.ID == environment.DefaultProfileID || profile.OwnerID == "" || profile.OwnerID == defaultProfileOwner || profile.Revision != 1 || profile.ArchivedAt != nil {
		return errors.New("invalid new environment profile identity")
	}
	name, err := environment.NormalizeName(profile.Name)
	if err != nil {
		return err
	}
	if err := profile.Definition.Validate(); err != nil {
		return err
	}
	profile.Name = name
	profile.Active = true
	profile.Status = "preparing"
	profile.Desired, profile.Ready = nil, nil
	profile.Failure = ""
	profile.PreparationRequestedAt = profile.CreatedAt.UTC()
	if profile.PreparationRequestedAt.IsZero() {
		profile.PreparationRequestedAt = time.Now().UTC()
	}
	_, err = s.profileCollection().InsertOne(ctx, profile)
	if mongo.IsDuplicateKeyError(err) {
		return environment.ErrProfileNameTaken
	}
	return err
}

func (s *Store) EnvironmentProfile(ctx context.Context, ownerID, id string) (environment.Profile, error) {
	filter := bson.M{"_id": id, "owner_id": ownerID, "active": true}
	if id == environment.DefaultProfileID {
		filter["owner_id"] = defaultProfileOwner
	}
	var profile environment.Profile
	err := s.profileCollection().FindOne(ctx, filter).Decode(&profile)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	return profile, err
}

func (s *Store) ListEnvironmentProfiles(ctx context.Context, ownerID string) ([]environment.Profile, error) {
	cursor, err := s.profileCollection().Find(ctx, bson.M{"owner_id": bson.M{"$in": bson.A{ownerID, defaultProfileOwner}}, "active": true}, options.Find().SetSort(bson.D{{Key: "owner_id", Value: -1}, {Key: "created_at", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	profiles := []environment.Profile{}
	if err := cursor.All(ctx, &profiles); err != nil {
		return nil, err
	}
	return profiles, nil
}

func (s *Store) ListDesiredEnvironmentProfiles(ctx context.Context) ([]environment.Profile, error) {
	cursor, err := s.profileCollection().Find(ctx, bson.M{"active": true})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	profiles := []environment.Profile{}
	if err := cursor.All(ctx, &profiles); err != nil {
		return nil, err
	}
	slices.SortFunc(profiles, func(a, b environment.Profile) int {
		return a.PreparationOrder().Compare(b.PreparationOrder())
	})
	return profiles, nil
}

// VisitActiveEnvironmentProfilesByWorkspaceBuild reads only the current
// Desired and profile fields needed to correlate a build failure.
func (s *Store) VisitActiveEnvironmentProfilesByWorkspaceBuild(ctx context.Context, key string, visit func(environment.Profile)) error {
	filter := bson.M{"active": true, "desired.workspace_build_key": key}
	projection := bson.M{"revision": 1, "desired.workspace_build_key": 1, "desired.environment_fingerprint": 1}
	cursor, err := s.profileCollection().Find(ctx, filter, options.Find().SetProjection(projection).SetBatchSize(32))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for ctx.Err() == nil && cursor.Next(ctx) {
		var profile environment.Profile
		if err := cursor.Decode(&profile); err != nil {
			return err
		}
		visit(profile)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return cursor.Err()
}

// UpdateEnvironmentProfileCAS keeps a successful resolution when only the
// name or component order changes. A component edit becomes a pending
// candidate (definitionEdit); the live definition and its verified release
// keep serving until the candidate is promoted.
func (s *Store) UpdateEnvironmentProfileCAS(ctx context.Context, ownerID, id string, revision int64, name string, definition environment.Definition, now time.Time) (environment.Profile, error) {
	if err := s.checkMutation(); err != nil {
		return environment.Profile{}, err
	}
	if id == environment.DefaultProfileID || ownerID == "" || revision < 1 {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	name, err := environment.NormalizeName(name)
	if err != nil {
		return environment.Profile{}, err
	}
	if err := definition.Validate(); err != nil {
		return environment.Profile{}, err
	}
	current, err := s.EnvironmentProfile(ctx, ownerID, id)
	if err != nil {
		return environment.Profile{}, err
	}
	if current.Revision != revision {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	return s.writeDefinitionEdit(ctx, current, name, definition, now)
}

// writeDefinitionEdit applies the edit decided from observed. Any change of
// revision or publication since that observation is a conflict.
func (s *Store) writeDefinitionEdit(ctx context.Context, observed environment.Profile, name string, definition environment.Definition, now time.Time) (environment.Profile, error) {
	update := definitionEdit(observed, definition, now)
	update["$set"].(bson.M)["name"] = name
	filter := bson.M{"_id": observed.ID, "owner_id": observed.OwnerID, "revision": observed.Revision, "active": true}
	fencePublication(filter, observed)
	var updated environment.Profile
	err := s.profileCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	if mongo.IsDuplicateKeyError(err) {
		return environment.Profile{}, environment.ErrProfileNameTaken
	}
	return updated, err
}

// DiscardEnvironmentCandidateCAS removes a pending definition edit and its
// preparation. The live definition and its verified release keep serving, and
// the revision advances so a build of the discarded candidate cannot publish.
func (s *Store) DiscardEnvironmentCandidateCAS(ctx context.Context, ownerID, id string, revision int64, now time.Time) (environment.Profile, error) {
	if err := s.checkMutation(); err != nil {
		return environment.Profile{}, err
	}
	if id == environment.DefaultProfileID || ownerID == "" || revision < 1 {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	set, unset := bson.M{"updated_at": now.UTC()}, bson.M{"pending_definition": ""}
	restartPreparation(set, unset)
	filter := bson.M{"_id": id, "owner_id": ownerID, "revision": revision, "active": true, "pending_definition": bson.M{"$exists": true}}
	var updated environment.Profile
	err := s.profileCollection().FindOneAndUpdate(ctx, filter, profileUpdate(set, unset), options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		if _, readErr := s.EnvironmentProfile(ctx, ownerID, id); errors.Is(readErr, environment.ErrProfileNotFound) {
			return environment.Profile{}, readErr
		}
		return environment.Profile{}, environment.ErrProfileConflict
	}
	return updated, err
}

func (s *Store) ArchiveEnvironmentProfileCAS(ctx context.Context, ownerID, id string, revision int64, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if id == environment.DefaultProfileID || revision < 1 {
		return environment.ErrProfileConflict
	}
	result, err := s.profileCollection().UpdateOne(ctx, bson.M{"_id": id, "owner_id": ownerID, "revision": revision, "active": true}, bson.M{"$set": bson.M{"active": false, "archived_at": now.UTC(), "updated_at": now.UTC(), "status": "archived"}, "$inc": bson.M{"revision": 1}})
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		return environment.ErrProfileConflict
	}
	return nil
}

func fenceEnvironmentRetryIntent(filter bson.M, current environment.Profile) {
	filter["retry_sequence"] = current.RetrySequence
	if current.RetrySequence == 0 {
		// Zero-valued fields are omitted by the current Profile BSON schema.
		filter["retry_sequence"] = bson.M{"$in": bson.A{int64(0), nil}}
	}
	if current.RetryRequested {
		filter["retry_requested"] = true
	} else {
		filter["retry_requested"] = bson.M{"$ne": true}
	}
}
func (s *Store) RequestEnvironmentRetryCAS(ctx context.Context, ownerID, id string, revision int64, expectedPreparation string, config tools.ServiceConfig, now time.Time) (environment.Profile, error) {
	if err := s.checkMutation(); err != nil {
		return environment.Profile{}, err
	}
	current, err := s.EnvironmentProfile(ctx, ownerID, id)
	if err != nil {
		return current, err
	}
	if current.Revision != revision || expectedPreparation == "" {
		return current, environment.ErrProfileConflict
	}
	projected, err := s.ProjectEnvironmentProfiles(ctx, []environment.Profile{current}, config, now)
	if err != nil {
		return current, err
	}
	if current.RetryRequested && current.RetryIdentity == expectedPreparation {
		return current, nil
	}
	preparation := projected[0].Preparation
	if preparation.Identity != expectedPreparation {
		return current, environment.ErrProfileConflict
	}
	// The same accepted intent is returned after a lost response. It cannot
	// increment RetrySequence again or reset the shared artifact's cycle.
	if current.RetryRequested {
		return current, environment.ErrProfileConflict
	}
	if !preparation.CanRetry {
		return current, environment.ErrProfileConflict
	}
	filter := bson.M{"_id": id, "revision": revision, "active": true, "retry_requested": bson.M{"$ne": true}, "owner_id": current.OwnerID}
	fenceEnvironmentRetryIntent(filter, current)
	if current.Work != nil {
		filter["work.fence"] = current.Work.Fence
	} else {
		filter["work"] = bson.M{"$exists": false}
	}
	if target := current.UnitDesired; target != nil && target.EnvironmentFingerprint == preparation.DesiredFingerprint {
		filter["unit_desired.environment_fingerprint"] = target.EnvironmentFingerprint
	} else if current.Desired != nil {
		filter["desired.environment_fingerprint"] = current.Desired.EnvironmentFingerprint
	} else {
		filter["desired"] = bson.M{"$exists": false}
	}
	update := bson.M{"$set": bson.M{"retry_requested": true, "retry_identity": expectedPreparation, "retry_artifact_generation": preparation.ArtifactGeneration, "retry_fingerprint": preparation.DesiredFingerprint, "retry_catalog_generations": preparation.CatalogGenerations, "retry_work_fence": preparation.WorkFence, "preparation_retry_at": now.UTC(), "updated_at": now.UTC()}, "$inc": bson.M{"retry_sequence": 1},
		"$unset": bson.M{"preparation_failure": ""}}
	var profile environment.Profile
	err = s.profileCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&profile)
	if err != nil {
		latest, readErr := s.EnvironmentProfile(ctx, ownerID, id)
		if readErr == nil && latest.Revision == revision && latest.RetryRequested && latest.RetryIdentity == expectedPreparation {
			return latest, nil
		}
		return profile, environment.ErrProfileConflict
	}
	return profile, err
}

// The tools Worker persists its preparation failures through these methods.
var _ tools.ProfilePreparationFailureRepository = (*Store)(nil)

// preparationFailureFence matches the profile revision, its Retry intent and
// the failure record the worker read, so a concurrent edit, Retry or newer
// record wins over this write.
func preparationFailureFence(profile environment.Profile) bson.M {
	filter := bson.M{"_id": profile.ID, "revision": profile.Revision, "active": true}
	fenceEnvironmentRetryIntent(filter, profile)
	if previous := profile.PreparationFailure; previous != nil {
		filter["preparation_failure.definition"] = previous.Definition
		filter["preparation_failure.retry_sequence"] = previous.RetrySequence
		filter["preparation_failure.attempts"] = previous.Attempts
		filter["preparation_failure.failed_at"] = previous.FailedAt.UTC()
	} else {
		filter["preparation_failure"] = bson.M{"$exists": false}
	}
	return filter
}

// RecordProfilePreparationFailureCAS saves the worker's failed attempt and its
// next attempt time. consumeRetry also ends the profile-owned Retry that
// started this attempt.
func (s *Store) RecordProfilePreparationFailureCAS(ctx context.Context, profile environment.Profile, failure environment.PreparationFailure, consumeRetry bool) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	failure.FailedAt, failure.NextAttemptAt = failure.FailedAt.UTC().Truncate(time.Millisecond), failure.NextAttemptAt.UTC().Truncate(time.Millisecond)
	set := bson.M{"preparation_failure": failure}
	if consumeRetry {
		set["retry_requested"] = false
	}
	result, err := s.profileCollection().UpdateOne(ctx, preparationFailureFence(profile), bson.M{"$set": set, "$inc": bson.M{"state_revision": 1}})
	return err == nil && result.MatchedCount == 1, err
}

// ClearProfilePreparationFailureCAS removes the record after a real outcome:
// the target was recorded or found recorded.
func (s *Store) ClearProfilePreparationFailureCAS(ctx context.Context, profile environment.Profile) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if profile.PreparationFailure == nil {
		return false, nil
	}
	result, err := s.profileCollection().UpdateOne(ctx, preparationFailureFence(profile), bson.M{"$unset": bson.M{"preparation_failure": ""}, "$inc": bson.M{"state_revision": 1}})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) MarkEnvironmentRetryScheduledCAS(ctx context.Context, id string, revision, sequence int64, fingerprint string, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter := bson.M{"_id": id, "revision": revision, "retry_sequence": sequence, "retry_requested": true, "active": true}
	if fingerprint != "" {
		filter["$or"] = bson.A{bson.M{"desired.environment_fingerprint": fingerprint}, bson.M{"unit_desired.environment_fingerprint": fingerprint}}
	} else {
		filter["desired"] = bson.M{"$exists": false}
	}
	result, err := s.profileCollection().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"retry_requested": false, "updated_at": now.UTC()}})
	return err == nil && result.MatchedCount == 1, err
}
