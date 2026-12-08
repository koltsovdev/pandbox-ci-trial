package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const TabClosesCollection = "tab_closes"

func (s *Store) LoadTabClose(ctx context.Context, id string) (terminal.CloseOperation, error) {
	var operation terminal.CloseOperation
	err := s.database.Collection(TabClosesCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&operation)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = terminal.ErrNotFound
	}
	return operation, err
}
func (s *Store) SaveTabClose(ctx context.Context, operation terminal.CloseOperation) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(TabClosesCollection).ReplaceOne(ctx, bson.M{"_id": operation.ID}, operation, options.Replace().SetUpsert(true))
	return err
}

func (s *Store) PendingTabCloses(ctx context.Context, scope terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	states := bson.A{terminal.CloseStopping, terminal.CloseClosing, terminal.CloseDeleting}
	if scope.Fencing {
		states = append(states, terminal.CloseQuestion, terminal.CloseDeleted)
	}
	filter := bson.M{"state": bson.M{"$in": states}}
	if scope.OwnerID != "" {
		filter["owner_id"] = scope.OwnerID
	}
	if scope.SessionID != "" {
		filter["session_id"] = scope.SessionID
	}
	cursor, err := s.database.Collection(TabClosesCollection).Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var operations []terminal.CloseOperation
	err = cursor.All(ctx, &operations)
	return operations, err
}
