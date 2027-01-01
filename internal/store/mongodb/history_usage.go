package mongodb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The use of the conversation history: MongoDB's quick count, a hint that
// a round may be due, and the keeper's estimate, a pass over every
// document, which a round relies on and the settings page shows.

// namespaceNotFound is MongoDB's error code for a collection that does not
// exist.
const namespaceNotFound = 26

// History categories of the breakdown.
const (
	categoryMessages = "messages"
	categoryTools    = "tools"
	categoryOther    = "other_content"
	categoryService  = "service"
)

// HistoryCollectionUsage is one collection of the use.
type HistoryCollectionUsage struct {
	Name           string     `json:"name"`
	UsedBytes      int64      `json:"used_bytes"`
	Records        int64      `json:"records"`
	OldestRecordAt *time.Time `json:"oldest_record_at,omitempty"`
}

// HistoryCategoryUsage is one category of the breakdown.
type HistoryCategoryUsage struct {
	Name      string `json:"name"`
	UsedBytes int64  `json:"used_bytes"`
}

// HistoryEstimate is one pass over the history documents.
type HistoryEstimate struct {
	steps       int
	StartedAt   time.Time                `json:"started_at"`
	FinishedAt  *time.Time               `json:"finished_at,omitempty"`
	UsedBytes   int64                    `json:"used_bytes"`
	Collections []HistoryCollectionUsage `json:"collections"`
	Categories  []HistoryCategoryUsage   `json:"categories"`
}

// historyCollections are the collections of the use, in pass order.
var historyCollections = []string{ConversationEventsCollection, ConversationMessagesCollection, ConversationsCollection, ConversationRetentionCollection}

// quickHistoryUse is MongoDB's own count of the documents' bytes: a hint
// that a round may be due, never a reason to remove anything.
func (s *Store) quickHistoryUse(ctx context.Context) (int64, error) {
	total := int64(0)
	for _, name := range historyCollections {
		cursor, err := s.database.Collection(name).Aggregate(ctx, mongo.Pipeline{{{Key: "$collStats", Value: bson.M{"storageStats": bson.M{}}}}})
		if err != nil {
			var command mongo.CommandError
			if errors.As(err, &command) && command.Code == namespaceNotFound {
				continue
			}
			return 0, err
		}
		var rows []struct {
			Stats struct {
				Size int64 `bson:"size"`
			} `bson:"storageStats"`
		}
		if err := cursor.All(ctx, &rows); err != nil {
			return 0, err
		}
		if len(rows) > 1 {
			return 0, fmt.Errorf("%s: %d statistics rows: unsupported topology", name, len(rows))
		}
		for _, row := range rows {
			total += row.Stats.Size
		}
	}
	return total, nil
}

// estimateUse runs one complete pass, in steps of stepDocs documents. Only
// a complete pass is published; an error or the end of ctx drops it.
func (k *HistoryKeeper) estimateUse(ctx context.Context) (*HistoryEstimate, error) {
	estimate := &HistoryEstimate{StartedAt: k.now().UTC()}
	byCategory := map[string]int64{}
	k.mu.Lock()
	k.estimating = estimate
	k.mu.Unlock()
	for _, name := range historyCollections {
		usage := HistoryCollectionUsage{Name: name}
		var position *stepPosition
		for done := false; !done; {
			var err error
			started := k.now()
			if position, done, err = k.store.estimateStep(ctx, name, position, k.stepDocs, &usage, byCategory); err != nil {
				return nil, err
			}
			estimate.steps++
			if name == ConversationEventsCollection && !done {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(min(k.now().Sub(started), 5*time.Second)):
				}
			}
		}
		estimate.Collections = append(estimate.Collections, usage)
		estimate.UsedBytes += usage.UsedBytes
	}
	finished := k.now().UTC()
	estimate.FinishedAt = &finished
	for _, name := range []string{categoryMessages, categoryTools, categoryOther, categoryService} {
		estimate.Categories = append(estimate.Categories, HistoryCategoryUsage{Name: name, UsedBytes: byCategory[name]})
	}
	k.mu.Lock()
	k.estimating, k.estimate = nil, estimate
	k.mu.Unlock()
	k.tellMeasured()
	return estimate, nil
}

// stepPosition is the last document a step read: its _id, and for events
// its time. Events are read by time, about the order they were stored in,
// so a step fetches their pages about in sequence; by _id it would jump
// between conversations, and a history larger than MongoDB's cache would
// be read into it many times over.
type stepPosition struct {
	At *time.Time `bson:"at"`
	ID string     `bson:"id"`
}

// stepOrder is how a step of a collection reads its documents after
// position: the filter, the sort, the index hint (none: _id) and the
// expression of a document's position. The expression is an ordered
// document: MongoDB compares documents field by field in their order, so
// the greatest position of a step is its last document by the sort.
func stepOrder(name string, position *stepPosition) (match bson.M, order, last bson.D, hint string) {
	match, order, last = bson.M{}, bson.D{{Key: "_id", Value: 1}}, bson.D{{Key: "id", Value: "$_id"}}
	if name == ConversationEventsCollection {
		order, last, hint = bson.D{{Key: "at", Value: 1}, {Key: "_id", Value: 1}}, bson.D{{Key: "at", Value: "$at"}, {Key: "id", Value: "$_id"}}, "at_order"
	}
	switch {
	case position == nil:
	case position.At != nil:
		match["$or"] = bson.A{bson.M{"at": bson.M{"$gt": *position.At}}, bson.M{"at": *position.At, "_id": bson.M{"$gt": position.ID}}}
	default:
		match["_id"] = bson.M{"$gt": position.ID}
	}
	return match, order, last, hint
}

// estimateStep sums the sizes of up to limit documents after position, by
// category: MongoDB sums them, only the sums are answered, and each step
// stays a short command. It returns the last document read and whether the
// collection is read whole.
func (s *Store) estimateStep(ctx context.Context, name string, position *stepPosition, limit int, usage *HistoryCollectionUsage, categories map[string]int64) (*stepPosition, bool, error) {
	match, order, last, hint := stepOrder(name, position)
	aggregate := options.Aggregate()
	if hint != "" {
		aggregate.SetHint(hint)
	}
	category, at := historyCategory(name)
	cursor, err := s.database.Collection(name).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: match}},
		{{Key: "$sort", Value: order}},
		{{Key: "$limit", Value: limit}},
		{{Key: "$group", Value: bson.M{"_id": category, "size": bson.M{"$sum": bson.M{"$bsonSize": "$$ROOT"}}, "records": bson.M{"$sum": 1},
			"oldest": bson.M{"$min": at}, "last": bson.M{"$max": last}}}},
	}, aggregate)
	if err != nil {
		var command mongo.CommandError
		if errors.As(err, &command) && command.Code == namespaceNotFound {
			return nil, true, nil // no such collection: nothing stored
		}
		return nil, false, err
	}
	var rows []struct {
		Category string       `bson:"_id"`
		Size     int64        `bson:"size"`
		Records  int64        `bson:"records"`
		Oldest   *time.Time   `bson:"oldest"`
		Last     stepPosition `bson:"last"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, false, err
	}
	read := int64(0)
	for _, row := range rows {
		usage.UsedBytes += row.Size
		usage.Records += row.Records
		categories[row.Category] += row.Size
		read += row.Records
		if row.Oldest != nil && (usage.OldestRecordAt == nil || row.Oldest.Before(*usage.OldestRecordAt)) {
			oldest := row.Oldest.UTC()
			usage.OldestRecordAt = &oldest
		}
		if position == nil || row.Last.after(*position) {
			next := row.Last
			position = &next
		}
	}
	return position, read < int64(limit), nil
}

// after orders two positions of one collection as its steps read them.
func (p stepPosition) after(other stepPosition) bool {
	if p.At != nil && other.At != nil && !p.At.Equal(*other.At) {
		return p.At.After(*other.At)
	}
	return p.ID > other.ID
}

// historyCategory is, for the documents of a collection, the expression of
// their breakdown category and of their time for the oldest record (none:
// not counted).
func historyCategory(name string) (category, at any) {
	switch name {
	case ConversationEventsCollection:
		return bson.M{"$switch": bson.M{"branches": bson.A{
			bson.M{"case": bson.M{"$in": bson.A{"$type", bson.A{conversation.EventUserInput, conversation.EventMessage, conversation.EventMessageEdited,
				conversation.EventAgentNotice, conversation.EventAgentText, conversation.EventUserQuestion}}}, "then": categoryMessages},
			bson.M{"case": bson.M{"$in": bson.A{"$type", bson.A{conversation.EventAgentTool, conversation.EventAgentBackground}}}, "then": categoryTools},
			bson.M{"case": bson.M{"$and": bson.A{bson.M{"$eq": bson.A{"$type", conversation.EventAgentSubagent}}, bson.M{"$eq": bson.A{"$data.kind", "tool"}}}},
				"then": categoryTools},
		}, "default": categoryOther}}, "$at"
	case ConversationMessagesCollection:
		return bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{"$kind", storageMarkerKind}}, categoryService, categoryMessages}}, // the marker is no message
			bson.M{"$switch": bson.M{"branches": bson.A{
				bson.M{"case": bson.M{"$eq": bson.A{"$kind", messageOutcomeKind}}, "then": "$accepted_at"},
				bson.M{"case": bson.M{"$eq": bson.A{"$kind", operationOutcomeKind}}, "then": "$requested_at"},
				bson.M{"case": bson.M{"$eq": bson.A{"$kind", storageMarkerKind}}, "then": nil},
			}, "default": "$created_at"}}
	}
	return categoryService, "$created_at"
}

// The states of the use: the last estimate ended; none ended yet and one
// runs; the last pass failed with none ended; none yet.
const (
	usageComplete   = "complete"
	usageEstimating = "estimating"
	usageFailed     = "failed"
	usageUnknown    = "unknown"
)

// HistoryUsage is what the keeper knows of the use.
type HistoryUsage struct {
	State      string           `json:"state"` // one of the usage states
	Estimate   *HistoryEstimate `json:"estimate,omitempty"`
	Estimating bool             `json:"estimating"`
	Error      string           `json:"error,omitempty"`
}

// Usage reports the last complete estimate; one older than historyStale is
// estimated again in the background.
func (k *HistoryKeeper) Usage() HistoryUsage {
	k.mu.Lock()
	defer k.mu.Unlock()
	usage := HistoryUsage{State: usageUnknown, Estimating: k.estimating != nil, Error: k.lastError}
	switch {
	case k.estimate != nil:
		usage.State = usageComplete
		estimate := *k.estimate
		estimate.Collections, estimate.Categories = slices.Clone(estimate.Collections), slices.Clone(estimate.Categories)
		usage.Estimate = &estimate
	case k.failed:
		usage.State = usageFailed
	case k.estimating != nil:
		usage.State = usageEstimating
	}
	stale := k.estimate == nil || k.estimate.FinishedAt == nil || k.now().Sub(*k.estimate.FinishedAt) > historyStale
	if stale && k.estimating == nil {
		k.mu.Unlock()
		k.forceEstimate()
		k.mu.Lock()
	}
	return usage
}

// OnMeasured sets who is told that Usage has a new estimate or failure. It may
// be set while the keeper runs.
func (k *HistoryKeeper) OnMeasured(measured func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.measured = measured
}

func (k *HistoryKeeper) tellMeasured() {
	k.mu.Lock()
	measured := k.measured
	k.mu.Unlock()
	if measured != nil {
		measured()
	}
}

// forceEstimate asks for a pass that estimates whatever the quick use says.
func (k *HistoryKeeper) forceEstimate() {
	k.mu.Lock()
	k.forced = true
	k.mu.Unlock()
	k.request(false)
}

// LimitChanged asks for a pass after the limit changed.
func (k *HistoryKeeper) LimitChanged() {
	k.mu.Lock()
	k.blocked, k.within, k.urgent = nil, nil, true
	k.mu.Unlock()
	k.request(true)
}
