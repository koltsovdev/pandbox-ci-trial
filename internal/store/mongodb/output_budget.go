package mongodb

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func outputPolicyPath(owner string) string {
	return fmt.Sprintf("execution_output_policies.%x", sha256.Sum256([]byte(owner)))
}
func (s *Store) LoadOutputPolicy(ctx context.Context, owner string, initial int64) (installation.OutputPolicy, error) {
	if err := s.checkMutation(); err != nil {
		return installation.OutputPolicy{}, err
	}
	if owner == "" {
		return installation.OutputPolicy{}, installation.ErrOutputPolicyInvalid
	}
	if err := installation.ValidateOutputStorageLimit(initial); err != nil {
		return installation.OutputPolicy{}, err
	}
	path := outputPolicyPath(owner)
	policy := installation.OutputPolicy{OwnerID: owner, Revision: 1, LedgerRevision: 1, Requested: initial, Effective: initial, Status: "applied", UsageKnown: true, Grants: map[string]installation.OutputGrant{}}
	_, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation", path: bson.M{"$exists": false}}, bson.M{"$set": bson.M{path: policy}})
	if err != nil {
		return policy, err
	}
	var document bson.Raw
	err = s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}, options.FindOne().SetProjection(bson.M{path: 1})).Decode(&document)
	if err != nil {
		return policy, err
	}
	value := document.Lookup("execution_output_policies", fmt.Sprintf("%x", sha256.Sum256([]byte(owner))))
	err = value.Unmarshal(&policy)
	if err == nil && policy.OwnerID != owner {
		return policy, installation.ErrOutputPolicyInvalid
	}
	return policy, err
}
func (s *Store) SaveOutputPolicy(ctx context.Context, policy installation.OutputPolicy, revision int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if policy.OwnerID == "" || policy.LedgerRevision != revision+1 {
		return installation.ErrOutputPolicyInvalid
	}
	path := outputPolicyPath(policy.OwnerID)
	result, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx, bson.M{"_id": "installation", path + ".owner_id": policy.OwnerID, path + ".ledger_revision": revision}, bson.M{"$set": bson.M{path: policy}})
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	if result.MatchedCount != 1 {
		return installation.ErrOutputPolicyConflict
	}
	return nil
}
