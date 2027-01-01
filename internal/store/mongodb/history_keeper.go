package mongodb

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// HistoryKeeper keeps the conversation history within its limit. "Used" is
// the sum of the BSON sizes of the documents of conversation_events,
// conversation_messages, conversations and conversation_retention: logical
// bytes, no indexes, not MongoDB's physical size.
//
// A round removes the oldest history only after a fresh complete estimate of
// the use (E) above the limit (L): a pass over every document, in steps that
// MongoDB sums (history_usage.go; parallel writes make it approximate, it is
// not a snapshot). A round plans to remove min(E - (L - H), R) bytes, H =
// max(16 MiB, 5 % of L), R = max(64 MiB, 25 % of L), oldest first: events by
// (at, _id), each taking the prefix of its conversation through it, and the
// whole message sets of settled conversations by their end, an event first
// at the same time. A unit counts with its real size and is taken even when
// larger than R. Each unit is marked durably first (an event floor, a
// message-set mark), so it is gone for readers at once, then deleted in
// portions. The next round reads the limit again and starts with a new
// estimate; the cycle ends when E <= L. An error stops the pass; the keeper
// retries it after a growing delay, first finishing every deletion left
// marked (also at start: an earlier Manager may have stopped in the middle
// of one). Open conversations' messages and every state document are never
// removed: the limit is soft.
//
// Between estimates, MongoDB's own count of the bytes (the quick use) tells
// whether a pass may be due. When it stays above the limit while an
// estimate found the use within it, the next estimate waits until the quick
// use grew by the room that estimate left.
type HistoryKeeper struct {
	store interface {
		HistoryPolicy(context.Context) (HistoryPolicy, error)
		estimateStep(context.Context, string, *stepPosition, int, *HistoryCollectionUsage, map[string]int64) (*stepPosition, bool, error)
		finishFloors(context.Context, bson.M) error
		finishMarkedSets(context.Context) error
		oldestUnits(context.Context, int64) ([]historyUnit, error)
		removeMessageSet(context.Context, string, int64, time.Time) error
		removeEventPrefix(context.Context, string, uint64) error
		conversationSandbox(context.Context, string) (string, string, error)
	}
	logger *slog.Logger
	now    func() time.Time
	// hysteresisMin and roundMin are the least H and R; checkEvery is the
	// least time between two passes; retryMin and retryMax bound the delay
	// before a failed pass is retried; stepDocs bounds a step of the
	// estimate (tests lower them).
	hysteresisMin, roundMin        int64
	checkEvery, retryMin, retryMax time.Duration
	stepDocs                       int
	// quickUse is the store's quick use (tests replace it).
	quickUse func(context.Context) (int64, error)

	wake chan struct{}
	mu   sync.Mutex
	// requested: work asked for and not started; settledSince: a
	// conversation settled since the last pass began; failed: the last
	// pass failed (retried after retryDelay); unfinished: deletions may be
	// left marked (at start, after a failure); forced: estimate whatever
	// the quick use says; retryDue: the retry of a failed pass is due;
	// urgent: the limit changed, a pass starts even while a failed one
	// waits for its retry; blocked: the use above the limit found nothing
	// to remove, at that quick use; within: the quick use the next estimate
	// waits for after one found the use within the limit while the quick
	// use was above it (that quick use plus the room the estimate left);
	// removed: who is told of removed events (history_removed.go);
	// measured: who is told that Usage has a new estimate or failure.
	requested, settledSince, failed, unfinished, forced, retryDue, urgent bool
	blocked, within                                                       *int64
	lastCheck                                                             time.Time
	firstEstimateAt                                                       time.Time
	retryDelay                                                            time.Duration
	estimating                                                            *HistoryEstimate // the pass in progress
	estimate                                                              *HistoryEstimate // the last complete pass
	lastError                                                             string
	removed                                                               func(ownerID, sessionID string)
	measured                                                              func()
}

const (
	historyStepDocs   = 20_000
	historyStartDelay = 3 * time.Minute
	historyRetryMin   = time.Minute
	historyRetryMax   = 10 * time.Minute
	historyCheckEvery = 10 * time.Second
	historyBlockedGap = 16 << 20
	historyStale      = 15 * time.Minute
	deletePortionDocs = 1000
	deletePortionSize = 32 << 20
	historyHysteresis = 16 << 20
	historyRoundMin   = 64 << 20
)

// NewHistoryKeeper makes the keeper of the store's history.
func NewHistoryKeeper(store *Store, logger *slog.Logger) *HistoryKeeper {
	return &HistoryKeeper{store: store, logger: logger, now: time.Now, wake: make(chan struct{}, 1), hysteresisMin: historyHysteresis, roundMin: historyRoundMin,
		checkEvery: historyCheckEvery, retryMin: historyRetryMin, retryMax: historyRetryMax, stepDocs: historyStepDocs, quickUse: store.quickHistoryUse, unfinished: true}
}

// Run finishes marked deletions at once. Below the limit the first full
// estimate gives startup time to finish, even across repeated event writes.
func (k *HistoryKeeper) Run(ctx context.Context) {
	k.firstEstimateAt = k.now().Add(historyStartDelay)
	start := time.After(historyStartDelay)
	k.request(true)
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-k.wake:
		case <-start:
			start = nil
			k.mu.Lock()
			k.requested = true
			k.mu.Unlock()
		case <-retry:
			k.mu.Lock()
			k.requested, k.retryDue = true, true
			k.mu.Unlock()
		}
		ran := false
		for k.take(ctx) {
			k.pass(ctx)
			ran = true
		}
		if !ran {
			continue // nothing tried: an armed retry stays as it is
		}
		retry = nil
		k.mu.Lock()
		if k.estimate != nil || k.failed {
			start = nil
		}
		if k.failed {
			k.retryDelay = min(max(2*k.retryDelay, k.retryMin), k.retryMax)
			retry = time.After(k.retryDelay)
		} else {
			k.retryDelay = 0
		}
		k.mu.Unlock()
	}
}

// RequestRetention asks for a pass: events were stored, or a conversation
// settled (then a blocked keeper looks again).
func (k *HistoryKeeper) RequestRetention(settled bool) { k.request(settled) }

func (k *HistoryKeeper) request(settled bool) {
	k.mu.Lock()
	k.requested = true
	k.settledSince = k.settledSince || settled
	k.mu.Unlock()
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// take starts the requested work, waiting out the check interval first: a
// request made meanwhile is the same work. After a failed pass only its
// retry or a limit change starts one; other requests wait for it.
func (k *HistoryKeeper) take(ctx context.Context) bool {
	k.mu.Lock()
	requested, wait := k.requested, k.checkEvery-k.now().Sub(k.lastCheck)
	if k.estimate == nil && !k.failed && !k.firstEstimateAt.IsZero() {
		wait = min(wait, k.firstEstimateAt.Sub(k.now()))
	}
	held := k.failed && !k.retryDue && !k.urgent
	k.mu.Unlock()
	if !requested || held || ctx.Err() != nil {
		return false
	}
	if wait > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.requested, k.retryDue, k.lastCheck = false, false, k.now()
	return true
}

// pass runs rounds while the use is above the limit, the limit read again
// before each.
func (k *HistoryKeeper) pass(ctx context.Context) {
	k.mu.Lock()
	changed := k.urgent
	k.urgent = false
	k.mu.Unlock()
	policy, err := k.store.HistoryPolicy(ctx)
	if err != nil {
		k.fail("limit_unreadable", "read the limit", err)
		return
	}
	quick, err := k.quickUse(ctx)
	if err != nil {
		k.fail("statistics_unreadable", "read the collection statistics", err)
		return
	}
	k.mu.Lock()
	reason := "over_limit"
	switch {
	case changed:
		reason = "limit_changed"
	case k.failed:
		reason = "retry"
	case k.forced:
		reason = "request"
	case k.estimate == nil && quick < policy.LimitBytes:
		reason = "start"
	}
	fresh := k.estimate == nil || k.failed || k.forced || k.unfinished
	blocked, within, settled, unfinished := k.blocked, k.within, k.settledSince, k.unfinished
	k.forced, k.settledSince = false, false // a settle during this pass asks again
	k.mu.Unlock()
	switch {
	case !fresh && quick <= policy.LimitBytes:
		return // the quick use is a hint only: nothing suggests a round
	case !fresh && blocked != nil && !settled && quick < *blocked+historyBlockedGap:
		return // nothing to remove at about this use; wait for a change
	case !fresh && within != nil && quick < *within:
		return // the quick use counts more than the estimate; wait for growth
	}
	if unfinished {
		if err := k.finishMarked(ctx); err != nil {
			k.fail("removal_unfinished", "finish the marked deletions", err)
			return
		}
		k.mu.Lock()
		k.unfinished = false
		k.mu.Unlock()
	}
	if reason == "start" && k.now().Before(k.firstEstimateAt) {
		return
	}
	for ctx.Err() == nil {
		estimate, err := k.estimateUse(ctx)
		if err != nil {
			k.fail("estimate_failed", "estimate the use", err)
			return
		}
		k.logger.Info("conversation history estimated", "reason", reason, "quick_bytes", quick, "limit_bytes", policy.LimitBytes,
			"duration_ms", estimate.FinishedAt.Sub(estimate.StartedAt).Milliseconds(), "steps", estimate.steps)
		if policy, err = k.store.HistoryPolicy(ctx); err != nil {
			k.fail("limit_unreadable", "read the limit", err)
			return
		}
		limit := policy.LimitBytes
		if estimate.UsedBytes <= limit {
			var within *int64
			if now, err := k.quickUse(ctx); err == nil && now > limit {
				due := now + limit - estimate.UsedBytes
				within = &due
			}
			k.settle(nil, within)
			return
		}
		removed, err := k.round(ctx, estimate.UsedBytes, limit)
		if err != nil {
			k.fail("removal_failed", "remove the oldest history", err)
			return
		}
		if removed == 0 {
			if now, err := k.quickUse(ctx); err == nil {
				quick = now // after this pass's own removals
			}
			k.settle(&quick, nil)
			k.logger.Warn("conversation history is above its limit with nothing to remove", "used_bytes", estimate.UsedBytes, "limit_bytes", limit)
			return
		}
	}
}

// fail records a failed pass: the error is logged, the usage reports only
// its stable code.
func (k *HistoryKeeper) fail(code, what string, err error) {
	k.logger.Warn("conversation history keeper could not "+what+"; it retries", "reason_code", code, "error", err)
	k.mu.Lock()
	k.failed, k.unfinished, k.lastError, k.estimating = true, true, code, nil
	k.mu.Unlock()
	k.tellMeasured()
}

func (k *HistoryKeeper) settle(blocked, within *int64) {
	k.mu.Lock()
	cleared := k.lastError != ""
	k.failed, k.lastError, k.blocked, k.within = false, "", blocked, within
	k.mu.Unlock()
	if cleared {
		k.tellMeasured() // the estimate was told of beside the old error
	}
}

// historyUnit is one unit a round removes: the prefix of a conversation's
// events through a sequence, or a settled conversation's message set.
type historyUnit struct {
	conversationID string
	through        uint64 // events: the last sequence of the prefix
	messages       bool   // a message set
	revision       int64  // the state revision the set was found settled at
}

// round removes the oldest units, about min(used - (limit - H), R) bytes.
// It reports how many units it removed; the next estimate measures them.
func (k *HistoryKeeper) round(ctx context.Context, used, limit int64) (int, error) {
	hysteresis := max(k.hysteresisMin, limit/20)
	cap := max(k.roundMin, limit/4)
	target := min(used-(limit-hysteresis), cap)
	units, err := k.store.oldestUnits(ctx, target)
	if err != nil {
		return 0, err
	}
	for _, unit := range units {
		if unit.messages {
			if err := k.store.removeMessageSet(ctx, unit.conversationID, unit.revision, k.now().UTC()); err != nil {
				return 0, err
			}
			continue
		}
		err := k.store.removeEventPrefix(ctx, unit.conversationID, unit.through)
		k.tellRemoved(ctx, unit.conversationID)
		if err != nil {
			return 0, err
		}
	}
	return len(units), nil
}

// oldestUnits plans the oldest units of about target bytes: the events in
// (at, _id) order, each extending its conversation's prefix, and the
// settled conversations' message sets by their end, merged by time.
func (s *Store) oldestUnits(ctx context.Context, target int64) ([]historyUnit, error) {
	events, err := s.database.Collection(ConversationEventsCollection).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$sort", Value: bson.D{{Key: "at", Value: 1}, {Key: "_id", Value: 1}}}},
		{{Key: "$project", Value: bson.M{"conversation_id": 1, "seq": 1, "at": 1, "size": bson.M{"$bsonSize": "$$ROOT"}}}},
	}, options.Aggregate().SetBatchSize(500).SetHint("at_order"))
	if err != nil {
		return nil, err
	}
	defer events.Close(ctx)
	sets, err := s.database.Collection(ConversationsCollection).Find(ctx,
		bson.M{"stopped_at": bson.M{"$exists": true}, "messages_removed_at": bson.M{"$exists": false}},
		options.Find().SetSort(bson.D{{Key: "stopped_at", Value: 1}, {Key: "_id", Value: 1}}).SetBatchSize(100))
	if err != nil {
		return nil, err
	}
	defer sets.Close(ctx)
	type eventRow struct {
		ConversationID string    `bson:"conversation_id"`
		Seq            int64     `bson:"seq"`
		At             time.Time `bson:"at"`
		Size           int64     `bson:"size"`
	}
	var nextEvent *eventRow
	var nextSet *conversation.Conversation
	readEvent := func() error {
		nextEvent = nil
		if events.Next(ctx) {
			var row eventRow
			if err := events.Decode(&row); err != nil {
				return err
			}
			nextEvent = &row
		}
		return events.Err()
	}
	readSet := func() error {
		for nextSet = nil; sets.Next(ctx); {
			var c conversation.Conversation
			if err := sets.Decode(&c); err != nil {
				return err
			}
			if c.Settled() && c.StoppedAt != nil {
				nextSet = &c
				return nil
			}
		}
		return sets.Err()
	}
	if err := readEvent(); err != nil {
		return nil, err
	}
	if err := readSet(); err != nil {
		return nil, err
	}
	prefixes := map[string]uint64{}
	var order []string
	var units []historyUnit
	planned := int64(0)
	for planned < target && (nextEvent != nil || nextSet != nil) {
		if nextEvent != nil && (nextSet == nil || !nextSet.StoppedAt.Before(nextEvent.At)) {
			row := *nextEvent
			if err := readEvent(); err != nil {
				return nil, err
			}
			// A row at or below its conversation's floor is a late write: it
			// is taken like any other, and the prefix removal deletes it (the
			// floor only rises).
			if _, ok := prefixes[row.ConversationID]; !ok {
				order = append(order, row.ConversationID)
			}
			prefixes[row.ConversationID] = max(prefixes[row.ConversationID], uint64(row.Seq))
			planned += row.Size
			continue
		}
		set := *nextSet
		if err := readSet(); err != nil {
			return nil, err
		}
		size, err := s.messageSetSize(ctx, set.ID)
		if err != nil {
			return nil, err
		}
		units = append(units, historyUnit{conversationID: set.ID, messages: true, revision: set.Revision})
		planned += size
	}
	for _, id := range order {
		// The prefix is the unit: events of it the walk did not reach (a
		// clock that went back) go with it.
		units = append(units, historyUnit{conversationID: id, through: prefixes[id]})
	}
	return units, nil
}

func (s *Store) messageSetSize(ctx context.Context, conversationID string) (int64, error) {
	return s.sumSizes(ctx, ConversationMessagesCollection, bson.M{"conversation_id": conversationID})
}

func (s *Store) sumSizes(ctx context.Context, name string, filter bson.M) (int64, error) {
	cursor, err := s.database.Collection(name).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$group", Value: bson.M{"_id": nil, "size": bson.M{"$sum": bson.M{"$bsonSize": "$$ROOT"}}}}},
	})
	if err != nil {
		return 0, err
	}
	var rows []struct {
		Size int64 `bson:"size"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].Size, nil
}

// removeMessageSet marks a settled conversation's message set removed, by a
// write guarded by the revision it was found settled at, then deletes it in
// portions. The questions of the conversation go with the mark. A conversation
// changed since is left for a later round.
func (s *Store) removeMessageSet(ctx context.Context, conversationID string, revision int64, at time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ConversationsCollection).UpdateOne(ctx,
		bson.M{"_id": conversationID, "revision": revision, "messages_removed_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"messages_removed_at": at}, "$unset": bson.M{"questions": ""}, "$inc": bson.M{"revision": 1}})
	if err != nil {
		return fmt.Errorf("mark the message set of %s removed: %w", conversationID, err)
	}
	if result.MatchedCount == 0 {
		return nil
	}
	return s.deleteInPortions(ctx, ConversationMessagesCollection, bson.M{"conversation_id": conversationID})
}

// deleteInPortions deletes what filter matches, a portion of at most
// deletePortionDocs documents and deletePortionSize bytes (at least one) at
// a time, by their IDs.
func (s *Store) deleteInPortions(ctx context.Context, name string, filter bson.M) error {
	collection := s.database.Collection(name)
	for {
		cursor, err := collection.Aggregate(ctx, mongo.Pipeline{
			{{Key: "$match", Value: filter}},
			{{Key: "$limit", Value: deletePortionDocs}},
			{{Key: "$project", Value: bson.M{"_id": 1, "size": bson.M{"$bsonSize": "$$ROOT"}}}},
		})
		if err != nil {
			return err
		}
		var rows []struct {
			ID   string `bson:"_id"`
			Size int64  `bson:"size"`
		}
		if err := cursor.All(ctx, &rows); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids, size := bson.A{}, int64(0)
		for _, row := range rows {
			if len(ids) > 0 && size+row.Size > deletePortionSize {
				break
			}
			ids, size = append(ids, row.ID), size+row.Size
		}
		if err := s.checkMutation(); err != nil {
			return err
		}
		deleted, err := collection.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}})
		if err != nil {
			return err
		}
		if deleted.DeletedCount < int64(len(ids)) {
			return fmt.Errorf("%s: deleted %d of %d selected documents", name, deleted.DeletedCount, len(ids))
		}
	}
}

// finishMarked completes the deletions marked before: every floor not
// deleted through, every marked message set with documents left. A
// removed set is no longer a unit, so nothing else would finish it.
func (k *HistoryKeeper) finishMarked(ctx context.Context) error {
	filter := bson.M{"kind": retentionFloorKind, "$expr": bson.M{"$lt": bson.A{bson.M{"$ifNull": bson.A{"$events_deleted_through", 0}}, "$events_through"}}}
	if err := k.store.finishFloors(ctx, filter); err != nil {
		return err
	}
	return k.store.finishMarkedSets(ctx)
}

// finishMarkedSets deletes what is left of the marked message sets: of the
// conversations that still have message documents (one distinct scan of
// the conversation index), those marked removed. A set whose deletion
// finished costs nothing here.
func (s *Store) finishMarkedSets(ctx context.Context) error {
	cursor, err := s.database.Collection(ConversationMessagesCollection).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$sort", Value: bson.D{{Key: "conversation_id", Value: 1}}}},
		{{Key: "$group", Value: bson.M{"_id": "$conversation_id"}}},
		{{Key: "$lookup", Value: bson.M{"from": ConversationsCollection, "localField": "_id", "foreignField": "_id", "as": "marked", "pipeline": mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"messages_removed_at": bson.M{"$exists": true}}}},
			{{Key: "$project", Value: bson.M{"_id": 1}}},
		}}}},
		{{Key: "$match", Value: bson.M{"marked.0": bson.M{"$exists": true}}}},
		{{Key: "$project", Value: bson.M{"_id": 1}}},
	})
	if err != nil {
		return err
	}
	var rows []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		if err := s.deleteInPortions(ctx, ConversationMessagesCollection, bson.M{"conversation_id": row.ID}); err != nil {
			return err
		}
	}
	return nil
}
