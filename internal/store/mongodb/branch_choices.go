package mongodb

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// BranchChoicesCollection holds what each owner last did with the source
// branch when merging: one document per owner and repository.
const BranchChoicesCollection = "merge_branch_choices"

var _ conversation.QuestionStore = (*Store)(nil)

type branchChoiceDocument struct {
	// ID is "<owner>/<host>/<project>"; the host is empty for GitLab.
	ID           string    `bson:"_id"`
	OwnerID      string    `bson:"owner_id"`
	Host         string    `bson:"host"`
	Project      string    `bson:"project"`
	DeleteBranch bool      `bson:"delete_branch"`
	DecidedAt    time.Time `bson:"decided_at"`
}

// RememberBranchChoice replaces only an earlier choice: merges can finish in
// another order than the user decided. With a later one stored the filter
// matches nothing and the insert hits its _id. A racing first write does the
// same, so the update is tried once more.
func (s *Store) RememberBranchChoice(ctx context.Context, choice conversation.BranchChoice) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	collection := s.database.Collection(BranchChoicesCollection)
	at := choice.DecidedAt.UTC().Truncate(time.Millisecond)
	filter := bson.M{"_id": choice.OwnerID + "/" + choice.Host + "/" + choice.Project, "decided_at": bson.M{"$lt": at}}
	update := bson.M{"$set": bson.M{"owner_id": choice.OwnerID, "host": choice.Host, "project": choice.Project,
		"delete_branch": choice.DeleteBranch, "decided_at": at}}
	_, err := collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		_, err = collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	}
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

func (s *Store) BranchChoices(ctx context.Context, owner string) ([]conversation.BranchChoice, error) {
	var documents []branchChoiceDocument
	if err := s.findAll(ctx, BranchChoicesCollection, bson.M{"owner_id": owner}, bson.M{}, &documents); err != nil {
		return nil, err
	}
	choices := make([]conversation.BranchChoice, 0, len(documents))
	for _, d := range documents {
		choices = append(choices, conversation.BranchChoice{OwnerID: d.OwnerID, Host: d.Host, Project: d.Project,
			DeleteBranch: d.DeleteBranch, DecidedAt: d.DecidedAt.UTC()})
	}
	return choices, nil
}

func branchChoiceValidator() bson.M {
	return jsonSchema([]string{"owner_id", "host", "project", "delete_branch", "decided_at"}, bson.M{
		"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "host": bson.M{"bsonType": "string"},
		"project":       bson.M{"bsonType": "string", "minLength": 1},
		"delete_branch": bson.M{"bsonType": "bool"}, "decided_at": bson.M{"bsonType": "date"},
	})
}
