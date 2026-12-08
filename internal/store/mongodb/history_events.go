package mongodb

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The history limit removes the oldest events of a conversation as a prefix
// of its sequences: a durable floor (a conversation_retention record) names
// the last removed sequence, written before the first deletion. Events are
// first stored in sequence order, each after all before it (the state is
// saved before its events, and a failed insert stops the rest), so every
// sequence ever stored is a prefix, and the floor, chosen among stored
// events, lies below every event not stored yet. An event at or below the
// floor was stored before: storing it again from a saved outbox is refused
// (ErrEventEvicted), never repeated. Reads start above the floor, so a write
// that lands below it late (an insert whose answer was lost, or one of an
// earlier Manager, committed after the deletion) is never served. Such a row
// is still counted in the use; the next removal round of the keeper deletes
// it among the oldest events, whichever conversation that round removes
// from.

// floorStripes serialize, per conversation, an insert's check of the floor
// with the insert, and the raise of the floor: within this process. Under a
// stripe nothing waits for anything else. Only a holder of the stripe
// remembers a floor: what it read or raised is the durable floor then, and
// no raise of that conversation runs meanwhile. A raise whose answer is
// lost may still move the durable floor, at once or later: its holder
// forgets the floor, so the next use reads the store, and the deletion the
// keeper finishes later from the floor it reads from the store remembers
// that floor first. Every deletion of this process is thus preceded in
// memory by its floor: a deleted event is never served or stored again. A
// reader without the stripe uses memory or reads the store, and remembers
// nothing.
const floorStripes = 256

// floorMemory bounds the floors kept in memory. Past it they are forgotten
// and read again.
const floorMemory = 4096

// eventFloors keeps the floors this process read or raised under their
// stripes.
type eventFloors struct {
	stripes [floorStripes]sync.Mutex
	mu      sync.Mutex
	known   map[string]uint64
}

func (f *eventFloors) stripe(conversationID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(conversationID))
	return &f.stripes[h.Sum32()%floorStripes]
}

func (f *eventFloors) cached(conversationID string) (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	floor, ok := f.known[conversationID]
	return floor, ok
}

// remember keeps the durable floor its stripe's holder read or raised.
func (f *eventFloors) remember(conversationID string, floor uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.known[conversationID]; !ok && len(f.known) >= floorMemory {
		f.known = nil
	}
	if f.known == nil {
		f.known = map[string]uint64{}
	}
	f.known[conversationID] = max(f.known[conversationID], floor)
}

// forget drops a floor its stripe's holder no longer knows.
func (f *eventFloors) forget(conversationID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.known, conversationID)
}

// floorDocument is a conversation's event floor.
type floorDocument struct {
	ID                   string    `bson:"_id"`
	Kind                 string    `bson:"kind"`
	ConversationID       string    `bson:"conversation_id"`
	EventsThrough        int64     `bson:"events_through"`
	EventsDeletedThrough int64     `bson:"events_deleted_through,omitempty"`
	UpdatedAt            time.Time `bson:"updated_at"` // when a removal last raised or used the floor, for an operator reading the store
}

func floorID(conversationID string) string { return retentionFloorKind + "|" + conversationID }

// eventFloor is the sequence through which a conversation's events are
// removed (0: none), from memory or the store; striped: the caller holds
// the conversation's stripe, and a floor read from the store is remembered.
func (s *Store) eventFloor(ctx context.Context, conversationID string, striped bool) (uint64, error) {
	if floor, ok := s.floors.cached(conversationID); ok {
		return floor, nil
	}
	floor, err := s.storedEventFloor(ctx, conversationID)
	if err == nil && striped {
		s.floors.remember(conversationID, floor)
	}
	return floor, err
}

func (s *Store) storedEventFloor(ctx context.Context, conversationID string) (uint64, error) {
	var document floorDocument
	err := s.database.Collection(ConversationRetentionCollection).FindOne(ctx, bson.M{"_id": floorID(conversationID), "kind": retentionFloorKind}).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the event floor of %s: %w", conversationID, err)
	}
	return uint64(document.EventsThrough), nil
}

// raiseEventFloor makes through the floor of a conversation, durably first.
func (s *Store) raiseEventFloor(ctx context.Context, conversationID string, through uint64) error {
	stripe := s.floors.stripe(conversationID)
	stripe.Lock()
	defer stripe.Unlock()
	if err := s.checkMutation(); err != nil {
		return err
	}
	var raised floorDocument
	err := s.database.Collection(ConversationRetentionCollection).FindOneAndUpdate(ctx, bson.M{"_id": floorID(conversationID)}, bson.M{
		"$max":         bson.M{"events_through": int64(through)},
		"$set":         bson.M{"updated_at": time.Now().UTC()},
		"$setOnInsert": bson.M{"kind": retentionFloorKind, "conversation_id": conversationID},
	}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&raised)
	if err != nil {
		// The raise may have been applied with its answer lost.
		s.floors.forget(conversationID)
		return fmt.Errorf("raise the event floor of %s: %w", conversationID, err)
	}
	s.floors.remember(conversationID, uint64(raised.EventsThrough)) // the durable floor, never lower
	return nil
}

// rememberFloor keeps a durable floor read from the store before its
// deletion is finished.
func (s *Store) rememberFloor(conversationID string, floor uint64) {
	stripe := s.floors.stripe(conversationID)
	stripe.Lock()
	defer stripe.Unlock()
	s.floors.remember(conversationID, floor)
}

// removeEventPrefix raises the floor, then deletes the prefix in portions
// and records how far the deletion went.
func (s *Store) removeEventPrefix(ctx context.Context, conversationID string, through uint64) error {
	if err := s.raiseEventFloor(ctx, conversationID, through); err != nil {
		return err
	}
	return s.deleteBelowFloor(ctx, conversationID, through)
}

// deleteBelowFloor deletes a conversation's events through the floor in
// portions, then records events_deleted_through.
func (s *Store) deleteBelowFloor(ctx context.Context, conversationID string, through uint64) error {
	filter := bson.M{"conversation_id": conversationID, "seq": bson.M{"$lte": int64(through)}}
	if err := s.deleteInPortions(ctx, ConversationEventsCollection, filter); err != nil {
		return err
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ConversationRetentionCollection).UpdateOne(ctx, bson.M{"_id": floorID(conversationID), "events_through": bson.M{"$gte": int64(through)}},
		bson.M{"$max": bson.M{"events_deleted_through": int64(through)}})
	return err
}

// finishFloors deletes the events below each floor filter matches, each
// floor remembered first: a raise whose answer was lost, or that this
// process did not make, may have left memory below it.
func (s *Store) finishFloors(ctx context.Context, filter bson.M) error {
	cursor, err := s.database.Collection(ConversationRetentionCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var floor floorDocument
		if err := cursor.Decode(&floor); err != nil {
			return err
		}
		s.rememberFloor(floor.ConversationID, uint64(floor.EventsThrough))
		if err := s.deleteBelowFloor(ctx, floor.ConversationID, uint64(floor.EventsThrough)); err != nil {
			return err
		}
	}
	return cursor.Err()
}

// insertEventAboveFloor stores an event unless the history limit removed
// its sequence already.
func (s *Store) insertEventAboveFloor(ctx context.Context, event conversation.Event) error {
	stripe := s.floors.stripe(event.ConversationID)
	stripe.Lock()
	defer stripe.Unlock()
	floor, err := s.eventFloor(ctx, event.ConversationID, true)
	if err != nil {
		return err
	}
	if event.Seq <= floor {
		return conversation.ErrEventEvicted
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	document := conversationEventDocument{ID: eventDocumentID(event.ConversationID, event.Seq), Event: event}
	_, err = s.database.Collection(ConversationEventsCollection).InsertOne(ctx, document)
	return err
}

func eventDocumentID(conversationID string, seq uint64) string {
	return fmt.Sprintf("%s:%020d", conversationID, seq)
}

// eventPageBytes bounds the events one read returns; a read returns at
// least one event, the largest allowed included (a document holds 16 MiB).
const eventPageBytes = 4 << 20

// The batches of an event read: the first holds firstEventBatch events (the
// one always returned and the next); each next one as many as the rest of
// the page holds at the average size read so far, plus the one that shows
// the page full, and at most eventBatchGrowth times the events read so far.
// Without them the first batch alone could carry 16 MiB for a 4 MiB page.
const (
	firstEventBatch  = 2
	eventBatchGrowth = 4
)

// eventsAfter reads, in sequence order, up to limit events above after and
// above the floor, bounded by eventPageBytes of the documents actually read.
// One ordered cursor: an event removed while it is open is simply not
// returned, and the read goes on to the events after it, so a removed prefix
// never hides the retained tail.
func (s *Store) eventsAfter(ctx context.Context, conversationID string, after uint64, limit int) ([]conversation.Event, error) {
	floor, err := s.eventFloor(ctx, conversationID, false)
	if err != nil {
		return nil, err
	}
	return s.readEventPage(ctx, conversationID, bson.M{"$gt": int64(max(after, floor))}, 1, limit)
}

func (s *Store) readEventPage(ctx context.Context, conversationID string, bounds bson.M, order, limit int) ([]conversation.Event, error) {
	cursor, err := s.database.Collection(ConversationEventsCollection).Find(ctx,
		bson.M{"conversation_id": conversationID, "seq": bounds},
		options.Find().SetSort(bson.D{{Key: "seq", Value: order}}).SetLimit(int64(limit)).SetBatchSize(firstEventBatch))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	events, total := []conversation.Event{}, 0
	for len(events) == 0 || total < eventPageBytes {
		if len(events) > 0 && cursor.RemainingBatchLength() == 0 {
			fits := (eventPageBytes-total)/(total/len(events)) + 1
			cursor.SetBatchSize(int32(min(fits, eventBatchGrowth*len(events), limit)))
		}
		if !cursor.Next(ctx) {
			break
		}
		size := len(cursor.Current)
		if len(events) > 0 && total+size > eventPageBytes {
			break
		}
		var document conversationEventDocument
		if err := cursor.Decode(&document); err != nil {
			return nil, err
		}
		events, total = append(events, document.Event), total+size
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// ConversationEventsEnd is the last sequence a conversation's events used:
// the last stored event or the floor, whichever is later.
//
// The last event is read before the floor: a removal between the two reads
// raises the floor before it deletes, so the floor read second covers what
// the removal took.
func (s *Store) ConversationEventsEnd(ctx context.Context, conversationID string) (uint64, error) {
	last, err := s.lastStoredEvent(ctx, conversationID)
	if err != nil {
		return 0, err
	}
	floor, err := s.eventFloor(ctx, conversationID, false)
	if err != nil {
		return 0, err
	}
	return max(floor, last), nil
}

func (s *Store) lastStoredEvent(ctx context.Context, conversationID string) (uint64, error) {
	var last struct {
		Seq int64 `bson:"seq"`
	}
	err := s.database.Collection(ConversationEventsCollection).FindOne(ctx, bson.M{"conversation_id": conversationID},
		options.FindOne().SetSort(bson.D{{Key: "seq", Value: -1}}).SetProjection(bson.M{"_id": 0, "seq": 1})).Decode(&last)
	if errors.Is(err, mongo.ErrNoDocuments) {
		last.Seq, err = 0, nil
	}
	return uint64(last.Seq), err
}
