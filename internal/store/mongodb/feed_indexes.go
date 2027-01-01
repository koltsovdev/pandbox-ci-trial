package mongodb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The feed's indexes are built apart from the schema: Initialize runs in a
// short start budget, and building them on a large journal can take
// longer. The server starts without them; the feed answers 503 until they
// are ready, everything else works.
//
// listIndexes lists an index while it is still being built, so a listing
// alone never makes the feed ready: only a createIndexes that succeeded
// (it returns at once for built indexes of the same definition and waits
// for a build of the same definition in progress) followed by a listing
// with the expected definitions does. A build stopped with mongod is not
// resumed by a standalone Mongo 7: the next start builds it again.

// FeedReady reports that the feed's indexes are built with their
// definitions.
func (s *Store) FeedReady() bool { return s.feedReady.Load() }

// errFeedIndexDefinition: an index has a feed index's name with another
// definition. It is never dropped; the feed stays unavailable.
var errFeedIndexDefinition = errors.New("a feed index has another definition")

// feedIndexFields are the only fields a feed index lists.
var feedIndexFields = []string{"v", "key", "name", "partialFilterExpression"}

// listFeedIndexes reports how many feed indexes are listed with their
// definitions, or errFeedIndexDefinition for one listed with another
// (other keys or their order, another partial filter or another option).
// A listed index may still be building.
func (s *Store) listFeedIndexes(ctx context.Context) (int, error) {
	cursor, err := s.database.Collection(ConversationEventsCollection).Indexes().List(ctx)
	if err != nil {
		return 0, fmt.Errorf("list the feed indexes: %w", err)
	}
	var listed []bson.D
	if err := cursor.All(ctx, &listed); err != nil {
		return 0, fmt.Errorf("list the feed indexes: %w", err)
	}
	byName := map[string]bson.D{}
	for _, entry := range listed {
		for _, field := range entry {
			if name, ok := field.Value.(string); ok && field.Key == "name" {
				byName[name] = entry
			}
		}
	}
	matching := 0
	for _, model := range feedIndexes() {
		name := feedIndexName(model.Options)
		entry, ok := byName[name]
		if !ok {
			continue
		}
		var key, partial any
		for _, field := range entry {
			switch {
			case field.Key == "key":
				key = field.Value
			case field.Key == "partialFilterExpression":
				partial = field.Value
			case !slices.Contains(feedIndexFields, field.Key):
				return 0, fmt.Errorf("%w: %s has option %s", errFeedIndexDefinition, name, field.Key)
			}
		}
		if !sameDocument(key, model.Keys) || !sameDocument(partial, feedPartialFilter(model.Options)) {
			return 0, fmt.Errorf("%w: %s", errFeedIndexDefinition, name)
		}
		matching++
	}
	return matching, nil
}

// BuildFeedIndexes makes the feed's indexes ready once: a listed conflict
// fails before any build; then createIndexes for all feed indexes in one command
// (one pass over the collection), and the listing is checked again.
func (s *Store) BuildFeedIndexes(ctx context.Context) error {
	if _, err := s.listFeedIndexes(ctx); err != nil {
		return err
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	if _, err := s.database.Collection(ConversationEventsCollection).Indexes().CreateMany(ctx, feedIndexes()); err != nil {
		if isIndexConflict(err) {
			return fmt.Errorf("%w: %w", errFeedIndexDefinition, err)
		}
		return fmt.Errorf("create the feed indexes: %w", err)
	}
	matching, err := s.listFeedIndexes(ctx)
	if err != nil {
		return err
	}
	if matching != len(feedIndexes()) {
		return errors.New("the feed indexes are not listed after their build")
	}
	s.feedReady.Store(true)
	return nil
}

// KeepFeedIndexes makes the feed's indexes ready and returns: building (or
// confirming) them until an attempt succeeds, an index is found with
// another definition, ctx ends or the store's mutation fence is lost. It
// logs one line per change of state: building, ready, failed with its
// reason.
func (s *Store) KeepFeedIndexes(ctx context.Context, logger *slog.Logger, build IndexBuild) {
	logger.Info("feed indexes building", "state", "building")
	s.keepIndex(ctx, logger, build, backgroundIndex{attempt: s.BuildFeedIndexes,
		readyLine: "feed indexes ready", failedLine: "feed indexes failed", conflict: errFeedIndexDefinition})
}

func feedIndexOptions(builder *options.IndexOptionsBuilder) options.IndexOptions {
	var opts options.IndexOptions
	for _, apply := range builder.Opts {
		_ = apply(&opts)
	}
	return opts
}

func feedIndexName(builder *options.IndexOptionsBuilder) string {
	if name := feedIndexOptions(builder).Name; name != nil {
		return *name
	}
	return ""
}

func feedPartialFilter(builder *options.IndexOptionsBuilder) any {
	return feedIndexOptions(builder).PartialFilterExpression
}

// sameDocument compares two documents as stored: their canonical extended
// JSON, key order and number types included.
func sameDocument(stored, expected any) bool {
	left, err := bson.MarshalExtJSON(stored, true, false)
	if err != nil {
		return false
	}
	right, err := bson.MarshalExtJSON(expected, true, false)
	return err == nil && string(left) == string(right)
}
