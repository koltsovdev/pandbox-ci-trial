package mongodb

import (
	"context"
	"errors"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const DeletedFilesCollection = "deleted_files"

func (s *Store) RetainDeletedFiles(ctx context.Context, record appRuntime.DeletedFiles) (appRuntime.DeletedFiles, error) {
	if err := s.checkMutation(); err != nil {
		return record, err
	}
	collection := s.database.Collection(DeletedFilesCollection)
	_, err := collection.UpdateOne(ctx, bson.M{"_id": record.ID}, bson.M{"$setOnInsert": record}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return record, err
	}
	err = collection.FindOne(ctx, bson.M{"_id": record.ID}).Decode(&record)
	return record, err
}
func (s *Store) ListDeletedFiles(ctx context.Context, installationID string) ([]appRuntime.DeletedFiles, error) {
	cursor, err := s.database.Collection(DeletedFilesCollection).Find(ctx, bson.M{"installation_id": installationID}, options.Find().SetSort(bson.D{{Key: "deleted_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []appRuntime.DeletedFiles
	err = cursor.All(ctx, &records)
	return records, err
}
func (s *Store) ForgetDeletedFiles(ctx context.Context, id string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(DeletedFilesCollection).DeleteOne(ctx, bson.M{"_id": id})
	return err
}

// Start the recovery window only after container absence is confirmed. A failed
// removal can take arbitrarily long; it must not spend the file recovery window.
func (s *Store) ConfirmDeletedFiles(ctx context.Context, id string, now time.Time) (appRuntime.DeletedFiles, error) {
	if err := s.checkMutation(); err != nil {
		return appRuntime.DeletedFiles{}, err
	}
	collection := s.database.Collection(DeletedFilesCollection)
	_, err := collection.UpdateOne(ctx, bson.M{"_id": id, "deletion_confirmed": false}, bson.M{"$set": bson.M{"deletion_confirmed": true, "deleted_at": now, "expires_at": now.Add(appRuntime.DeletedFilesRetention)}})
	if err != nil {
		return appRuntime.DeletedFiles{}, err
	}
	var record appRuntime.DeletedFiles
	err = collection.FindOne(ctx, bson.M{"_id": id}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return record, nil
	}
	return record, err
}
