package mongodb

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const sandboxCountField = "sandbox_count"

type sandboxMaximum struct {
	Maximum  int   `bson:"maximum"`
	Revision int64 `bson:"revision"`
}

// occupiedSandboxes matches the sandboxes that count toward the maximum: each
// one holds its slot until its deletion is confirmed.
func occupiedSandboxes(owner string) bson.M {
	return bson.M{"owner_id": owner, "namespace_slot": bson.M{"$exists": true}}
}

func (s *Store) sandboxMaximum(ctx context.Context) (sandboxMaximum, error) {
	document := struct {
		Saved sandboxMaximum `bson:"sandbox_count"`
	}{sandboxMaximum{Maximum: session.DefaultSandboxLimit}}
	projection := options.FindOne().SetProjection(bson.M{sandboxCountField: 1, "_id": 0})
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, projection).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = nil
	}
	return document.Saved, err
}

func (s *Store) LoadSandboxCount(ctx context.Context, owner string) (session.SandboxCount, error) {
	saved, err := s.sandboxMaximum(ctx)
	if err != nil {
		return session.SandboxCount{}, err
	}
	used, err := s.lifecycleCollection().CountDocuments(ctx, occupiedSandboxes(owner))
	if err != nil {
		return session.SandboxCount{}, err
	}
	return session.SandboxCount{Used: int(used), Maximum: saved.Maximum, Ceiling: session.MaxSandboxLimit, Revision: saved.Revision}, nil
}

// SaveSandboxMaximum applies to the next creation. It deletes nothing, also
// when more sandboxes exist than the new maximum.
func (s *Store) SaveSandboxMaximum(ctx context.Context, expected int64, maximum int) error {
	if maximum < 1 || maximum > session.MaxSandboxLimit {
		return session.ErrInvalidSandboxMaximum
	}
	if expected < 0 || expected == math.MaxInt64 {
		return session.ErrSandboxCountConflict
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	matched, err := s.replaceInstallationSetting(ctx, sandboxCountField, expected, sandboxMaximum{Maximum: maximum, Revision: expected + 1})
	if err == nil && !matched {
		return session.ErrSandboxCountConflict
	}
	return err
}
