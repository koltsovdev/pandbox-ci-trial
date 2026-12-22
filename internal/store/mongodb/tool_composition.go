package mongodb

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func compositionProfileFence(profile environment.Profile) bson.M {
	filter := bson.M{"_id": profile.ID, "revision": profile.Revision, "active": true}
	if profile.StateRevision == 0 {
		filter["$or"] = bson.A{bson.M{"state_revision": bson.M{"$exists": false}}, bson.M{"state_revision": int64(0)}}
	} else {
		filter["state_revision"] = profile.StateRevision
	}
	return filter
}

func (s *Store) SetToolCompositionDesired(ctx context.Context, profile environment.Profile, target environment.Resolution, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if target.Composition == nil || len(target.Composition.Units) != 0 ||
		profile.TargetDefinition().PublicationDefinition() != target.Composition.Definition {
		return false, errors.New("invalid desired tool composition")
	}
	result, err := s.profileCollection().UpdateOne(ctx, compositionProfileFence(profile), bson.M{
		"$set": bson.M{"unit_desired": target, "updated_at": now},
		"$inc": bson.M{"state_revision": 1},
	})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) PublishToolComposition(ctx context.Context, profile environment.Profile, release environment.Resolution, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if release.Composition == nil || !release.Composition.Ready() || release.Composition.Definition != profile.TargetDefinition().PublicationDefinition() {
		return false, errors.New("invalid verified tool composition")
	}
	buildKey, fingerprint, err := release.Identity()
	if err != nil || buildKey != release.WorkspaceBuildKey || fingerprint != release.EnvironmentFingerprint {
		return false, errors.New("tool composition identity changed")
	}
	if !release.ValidUntil.IsZero() && !now.Before(release.ValidUntil) {
		return false, nil
	}
	filter := bson.M{"_id": profile.ID, "revision": profile.Revision, "active": true,
		"unit_desired.environment_fingerprint": release.EnvironmentFingerprint,
		"unit_desired.composition.definition":  release.Composition.Definition,
		"unit_desired.resolved_at":             release.ResolvedAt.UTC(),
		"unit_desired.valid_until":             release.ValidUntil.UTC(),
	}
	if release.ValidUntil.IsZero() {
		filter["unit_desired.valid_until"] = bson.M{"$exists": false}
	}
	set := bson.M{"unit_ready": release, "updated_at": now, "retry_requested": false}
	unset := bson.M{"preparation_requested_at": "", "preparation_retry_at": "", "preparation_failure": ""}
	revision := bson.M{"state_revision": 1}
	if profile.PendingDefinition != nil {
		set["definition"] = *profile.PendingDefinition
		set["status"], set["failure"] = "preparing", ""
		unset["pending_definition"], unset["desired"], unset["frozen_input"] = "", "", ""
		revision["revision"] = 1
	}
	// Keep the saved image release for rollback. A changed definition must be
	// prepared by the old executable if it is restored.
	r, err := s.profileCollection().UpdateOne(ctx, filter, bson.M{"$set": set, "$unset": unset, "$inc": revision})
	return err == nil && r.MatchedCount == 1, err
}

func (s *Store) availableUnitRelease(ctx context.Context, release *environment.Resolution) (bool, error) {
	units := release.Composition.Units
	if len(units) == 0 {
		return true, nil
	}
	keys := make([]string, 0, len(units))
	for _, unit := range units {
		keys = append(keys, unit.QueueKey)
	}
	jobs, err := s.ListToolUnits(ctx, keys)
	if err != nil {
		return false, err
	}
	return matchingInstalledUnits(units, jobs), nil
}

func matchingInstalledUnits(units []artifact.ToolUnit, jobs map[string]tools.ToolUnitJob) bool {
	for _, unit := range units {
		job := jobs[unit.QueueKey]
		if current := job.Published; job.Stage == tools.UnitRetiring || current == nil || !unit.SameToolGeneration(*current) {
			return false
		}
	}
	return true
}

func (s *Store) ReadyMountedCodex(ctx context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	var profile environment.Profile
	err := s.profileCollection().FindOne(ctx, bson.M{"_id": environment.DefaultProfileID, "active": true}).Decode(&profile)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return artifact.LocalImage{}, nil, nil
	}
	if err != nil {
		return artifact.LocalImage{}, nil, err
	}
	// Default's published release fixes both the mount and its sign-in verdict.
	release := profile.PublishedComposition()
	if release == nil {
		return artifact.LocalImage{}, nil, nil
	}
	index := slices.IndexFunc(release.Tools, func(tool environment.Tool) bool { return tool.ID == "codex" })
	if index < 0 || index >= len(release.Composition.Units) {
		return artifact.LocalImage{}, nil, nil
	}
	key := release.Composition.Keys[index]
	rows, err := s.ListToolUnits(ctx, []string{key})
	if err != nil {
		return artifact.LocalImage{}, nil, err
	}
	row := rows[key]
	if row.Input.Tool == "codex" && matchingInstalledUnits(release.Composition.Units[index:index+1], rows) {
		return release.FrozenSandboxImage(), &release.Composition.Units[index], nil
	}
	return artifact.LocalImage{}, nil, nil
}
