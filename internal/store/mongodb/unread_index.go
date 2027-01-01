package mongodb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The unread count has an index of its own, built apart from the schema and
// from the feed's indexes: the server starts and the feed answers without
// it. Until it is ready the session list carries no count. Without it one
// count could read every event of a long conversation.
//
// It holds only messages from the first start with counts on. Without the
// date, a long conversation from before it, never opened since, would have
// every message read to answer zero. The date never changes, and the count
// names the same one, as MongoDB requires to use the index.
//
// createIndexes returns at once for a built index of the same definition and
// waits for a build in progress, so its success is what makes the count
// ready. An index of this name with another definition, the date included,
// is never dropped: there are no counts then.

const unreadIndexName = "unread_primary_v1"

// unreadEventTypes are the types conversation.Event.CountsAsUnread counts.
var unreadEventTypes = bson.A{conversation.EventAgentText, conversation.EventAgentFileExport}

// errUnreadIndexDefinition: the index was built for another date, or is
// another index of the same name. Trying again cannot help.
var errUnreadIndexDefinition = errors.New("the unread index has another definition")

func unreadIndex(from time.Time) mongo.IndexModel {
	return mongo.IndexModel{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "seq", Value: 1}},
		Options: options.Index().SetName(unreadIndexName).SetPartialFilterExpression(bson.D{
			{Key: "role", Value: conversation.Primary}, {Key: "type", Value: bson.D{{Key: "$in", Value: unreadEventTypes}}},
			{Key: "at", Value: bson.D{{Key: "$gte", Value: from}}}})}
}

// BuildUnreadIndex makes the count's index ready once, for the date
// StartUnreadCounting saved.
func (s *Store) BuildUnreadIndex(ctx context.Context) error {
	from := s.unreadFrom.Load()
	if from == nil {
		return errors.New("the start of the unread counts is not known")
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	if _, err := s.database.Collection(ConversationEventsCollection).Indexes().CreateOne(ctx, unreadIndex(*from)); err != nil {
		if isIndexConflict(err) {
			return fmt.Errorf("%w: %w", errUnreadIndexDefinition, err)
		}
		return fmt.Errorf("create the unread index: %w", err)
	}
	s.unreadReady.Store(true)
	return nil
}

// KeepUnreadIndex builds the index, trying again after a failure, and calls
// ready once it is built. It returns then, when ctx ends, when the store's
// mutation fence is lost or when the index has another definition.
func (s *Store) KeepUnreadIndex(ctx context.Context, logger *slog.Logger, build IndexBuild, ready func()) {
	s.keepIndex(ctx, logger, build, backgroundIndex{attempt: s.BuildUnreadIndex, ready: ready,
		readyLine: "unread index ready", failedLine: "unread index failed; the session list has no unread counts",
		conflict: errUnreadIndexDefinition, onConflict: func(err error) {
			logger.Error("unread index was built for another start date; the session list has no unread counts until the index is dropped and the server restarted",
				"state", "conflict", "index", unreadIndexName, "unread_from", s.unreadFrom.Load(), "error", err)
		}})
}

// StartUnreadCounting makes the installation's first start with unread counts
// the boundary below which nothing is unread. The date is written once: a
// later start, also after a return from an older version, keeps it.
func (s *Store) StartUnreadCounting(ctx context.Context, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	installations := s.database.Collection(InstallationsCollection)
	if _, err := installations.UpdateOne(ctx, bson.M{"_id": "installation", "unread_from": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"unread_from": now.UTC()}}); err != nil {
		return fmt.Errorf("save the start of the unread counts: %w", err)
	}
	var record struct {
		From time.Time `bson:"unread_from"`
	}
	if err := installations.FindOne(ctx, bson.M{"_id": "installation"}, options.FindOne().SetProjection(bson.M{"unread_from": 1})).Decode(&record); err != nil {
		return fmt.Errorf("read the start of the unread counts: %w", err)
	}
	if record.From.IsZero() {
		return errors.New("the start of the unread counts was not saved")
	}
	s.unreadFrom.Store(&record.From)
	return nil
}
