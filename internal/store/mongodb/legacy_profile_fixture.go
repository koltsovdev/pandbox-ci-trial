//go:build integration || e2e

package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// SetLegacyFixtureTarget seeds a previous release's profile row for admission
// and retention tests. The deployed Worker only writes unit compositions.
func (s *Store) SetLegacyFixtureTarget(ctx context.Context, id string, revision int64, target environment.Resolution, now time.Time) (bool, error) {
	result, err := s.profileCollection().UpdateOne(ctx, bson.M{"_id": id, "revision": revision, "active": true},
		bson.M{"$set": bson.M{"desired": target, "updated_at": now, "status": "preparing"}, "$inc": bson.M{"state_revision": 1}})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) PublishLegacyFixture(ctx context.Context, id string, revision int64, fingerprint string, ready environment.Resolution, now time.Time) (bool, error) {
	if ready.EnvironmentFingerprint != fingerprint {
		return false, errors.New("fixture fingerprint mismatch")
	}
	filter := bson.M{"_id": id, "revision": revision, "active": true,
		"desired.environment_fingerprint": fingerprint, "desired.resolved_at": ready.ResolvedAt.UTC()}
	var p environment.Profile
	if err := s.profileCollection().FindOne(ctx, filter).Decode(&p); errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	set := bson.M{"ready": ready, "published_definition": p.TargetDefinition().PublicationDefinition(),
		"updated_at": now, "status": "ready", "failure": ""}
	inc := bson.M{"state_revision": 1}
	update := bson.M{"$set": set, "$inc": inc}
	if p.PendingDefinition != nil {
		set["definition"] = *p.PendingDefinition
		inc["revision"] = 1
		update["$unset"] = bson.M{"pending_definition": ""}
	}
	result, err := s.profileCollection().UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) failLegacyFixtureResolution(ctx context.Context, observed environment.Profile, reason string, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if len(reason) > 2048 {
		reason = reason[:2048]
	}
	filter := bson.M{"_id": observed.ID, "revision": observed.Revision, "active": true, "updated_at": observed.UpdatedAt.UTC(), "state_revision": bson.M{"$in": bson.A{observed.StateRevision, nil}}}
	if observed.StateRevision != 0 {
		filter["state_revision"] = observed.StateRevision
	}
	if observed.Desired != nil {
		filter["desired.environment_fingerprint"] = observed.Desired.EnvironmentFingerprint
		filter["desired.resolved_at"] = observed.Desired.ResolvedAt.UTC()
	} else {
		filter["desired"] = bson.M{"$exists": false}
	}
	if observed.UnitDesired != nil {
		filter["unit_desired.environment_fingerprint"] = observed.UnitDesired.EnvironmentFingerprint
		filter["unit_desired.resolved_at"] = observed.UnitDesired.ResolvedAt.UTC()
	}
	// Failure belongs to candidate preparation. Never revoke a published release.
	// An identical observation must not push the user's Retry cooldown forward.
	filter["$or"] = bson.A{bson.M{"status": bson.M{"$ne": "failed"}}, bson.M{"failure": bson.M{"$ne": reason}}}
	result, err := s.profileCollection().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"status": "failed", "failure": reason, "updated_at": now.UTC()}, "$inc": bson.M{"state_revision": 1}})
	return err == nil && result.MatchedCount == 1, err
}
