package mongodb

import (
	"context"
	"errors"
	"slices"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The reads of a device's conversation feed, built on request from the one
// event journal. Each read is bounded by the shape of its index, not by the
// number of events a component has: a window of the journal by seq, or one
// seek (limit 1 on each branch) for the first or the latest fact of a kind.
// Every read is bounded by (above, through]: above at least the floor,
// through the answer's fact boundary. Every read also spends the answer's
// FeedBudget: the bytes of every document it read, counted as stored
// before it is decoded, those a read drops after reading included. A query against a partial index
// repeats its filter exactly (the same type or the same $in), so the
// planner can use it, and names it in a hint.

// The feed's indexes on conversation_events, built apart from the schema
// (feed_indexes.go). A changed definition takes a new name; an index is
// never dropped to be built again.
const (
	feedMessageIndex = "feed_message_v1"
	feedToolIndex    = "feed_tool_series_v1"
	feedClosingIndex = "feed_closing_v1"
	feedTurnIndex    = "feed_turn_v1"
)

// feedClosingTypes are the events that can close an open tool other than
// its turn's end: a process's end or a new process of its role, the
// conversation's end (also under its older name, pair.status), a loss of
// the role's output.
var feedClosingTypes = bson.A{conversation.EventAgentStatus, conversation.EventAgentProcess, conversation.EventConversationStatus, legacyPairStatus,
	conversation.EventAgentOutputGap}

// legacyPairStatus is the name conversation.status was stored under by
// older releases.
const legacyPairStatus = "pair.status"

func feedIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		// A message's events by kind: its origin, its latest edit, its latest
		// delivery transition, each one seek.
		{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "data.message_id", Value: 1}, {Key: "type", Value: 1}, {Key: "seq", Value: 1}},
			Options: options.Index().SetName(feedMessageIndex).SetPartialFilterExpression(bson.M{"data.message_id": bson.M{"$exists": true}})},
		// A tool id's series (FeedToolSeries): its starts and results in seq
		// order, whatever their turn; a neighbour is one seek. Events of
		// another phase are not in it.
		{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "data.tool_id", Value: 1}, {Key: "role", Value: 1}, {Key: "generation", Value: 1},
			{Key: "execution_id", Value: 1}, {Key: "seq", Value: 1}},
			Options: options.Index().SetName(feedToolIndex).SetPartialFilterExpression(feedToolSeriesFilter())},
		// The closing facts by kind, role and the state or status that
		// closes: the first after a start is one seek per closing value.
		{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "type", Value: 1}, {Key: "role", Value: 1}, {Key: "data.state", Value: 1},
			{Key: "data.status", Value: 1}, {Key: "seq", Value: 1}},
			Options: options.Index().SetName(feedClosingIndex).SetPartialFilterExpression(bson.M{"type": bson.M{"$in": feedClosingTypes}})},
		// A turn's start and end and its plan snapshots, by the turn's scope.
		{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "role", Value: 1}, {Key: "generation", Value: 1}, {Key: "execution_id", Value: 1},
			{Key: "turn_id", Value: 1}, {Key: "type", Value: 1}, {Key: "seq", Value: 1}},
			Options: options.Index().SetName(feedTurnIndex).SetPartialFilterExpression(bson.M{"type": bson.M{"$in": bson.A{conversation.EventAgentTurn, conversation.EventAgentTodo}}})},
	}
}

// FeedEvent is an event as the feed read it, with the bytes the read
// spent on it.
type FeedEvent struct {
	conversation.Event
	Bytes int
}

// FeedBudget is what one answer may still read from the journal, in bytes
// as stored; every read of the answer spends it. A read that would pass
// it stops before decoding the document and reports ErrFeedBudget.
type FeedBudget struct{ left int }

// NewFeedBudget is a budget of bytes for one answer.
func NewFeedBudget(bytes int) *FeedBudget { return &FeedBudget{left: bytes} }

// Left is what the answer may still read.
func (b *FeedBudget) Left() int { return b.left }

// ErrFeedBudget: a read stopped because the answer's budget is spent. A
// window returns the events read before it, in its order; every other
// read returns nothing, and proves nothing.
var ErrFeedBudget = errors.New("the feed's read budget is spent")

// FeedTurnScope names a turn: its role, process generation and execution,
// and the turn.
type FeedTurnScope struct {
	Role        conversation.Role
	Generation  int
	ExecutionID string
	TurnID      string
}

// FeedToolSeries names a tool id's series: the agent.tool starts
// (phase started) and results (phase completed, failed ones included) of
// one tool id, role, process generation and execution, in seq order,
// whatever their turn. The feed pairs a start with the next event of its
// series and a result with the one before it (mobileview's tool rules).
// An event with an empty tool id, role or execution or no generation is in
// no series: the feed shows it alone (legacy_scope). An agent.tool event of
// another phase is in no series either: it is neither a start nor a
// result, and its neighbours see through it.
type FeedToolSeries struct {
	ToolID      string
	Role        conversation.Role
	Generation  int
	ExecutionID string
}

// Complete reports a series the feed can pair in.
func (series FeedToolSeries) Complete() bool {
	return series.ToolID != "" && series.Role != "" && series.Generation > 0 && series.ExecutionID != ""
}

// FeedToolPhases are the phases of a series' events.
var FeedToolPhases = []string{"started", "completed"}

// feedToolSeriesFilter is the series index's partial filter; its reads
// repeat it exactly.
func feedToolSeriesFilter() bson.D {
	return bson.D{{Key: "type", Value: conversation.EventAgentTool}, {Key: "data.phase", Value: bson.M{"$in": bson.A{FeedToolPhases[0], FeedToolPhases[1]}}}}
}

// FeedBounds is a feed read's fact boundary: the last stored event and the
// floor. The last event is read before the floor, as ConversationEventsEnd
// does: a removal between the two raises the floor first.
func (s *Store) FeedBounds(ctx context.Context, conversationID string) (floor, through uint64, err error) {
	last, err := s.lastStoredEvent(ctx, conversationID)
	if err != nil {
		return 0, 0, err
	}
	floor, err = s.storedEventFloor(ctx, conversationID)
	if err != nil {
		return 0, 0, err
	}
	return floor, max(floor, last), nil
}

// FeedFloor reads the floor again, before an answer is sent. Both read
// the stored floor, not this process's copy, so a removal by another
// Manager is seen (as conversation_history.go does).
func (s *Store) FeedFloor(ctx context.Context, conversationID string) (uint64, error) {
	return s.storedEventFloor(ctx, conversationID)
}

// FeedWindow reads up to limit events in (above, through], from the
// highest down (descending) or from the lowest up. With ErrFeedBudget it
// returns the events read before the budget ran out.
func (s *Store) FeedWindow(ctx context.Context, budget *FeedBudget, conversationID string, above, through uint64, limit int, descending bool) ([]FeedEvent, error) {
	order := 1
	if descending {
		order = -1
	}
	return s.feedFind(ctx, budget, bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "seq", Value: seqRange(above, through)}},
		bson.D{{Key: "seq", Value: order}}, limit, "conversation_seq_unique", nil)
}

// FeedEventsAt reads the events of the given seqs (bodies of events a
// proof read found), in seq order.
func (s *Store) FeedEventsAt(ctx context.Context, budget *FeedBudget, conversationID string, seqs []uint64) ([]FeedEvent, error) {
	if len(seqs) == 0 {
		return nil, nil
	}
	values := bson.A{}
	for _, seq := range seqs {
		values = append(values, int64(seq))
	}
	events, err := s.feedFind(ctx, budget, bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "seq", Value: bson.M{"$in": values}}},
		bson.D{{Key: "seq", Value: 1}}, len(seqs), "conversation_seq_unique", nil)
	if err != nil {
		return nil, err
	}
	return events, nil
}

// FeedMessageEvent is the first (or the latest) event of a message among
// types in (above, through]: one seek per type.
func (s *Store) FeedMessageEvent(ctx context.Context, budget *FeedBudget, conversationID, messageID string, types []string, above, through uint64, latest bool) (*FeedEvent, error) {
	return s.feedFindOne(ctx, budget, bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "data.message_id", Value: messageID},
		{Key: "type", Value: inTypes(types)}, {Key: "seq", Value: seqRange(above, through)}}, latest, feedMessageIndex)
}

// FeedToolNeighbour is the event of a series next after seq (or, before,
// the one before it), in (above, through] either way: one seek of one or
// two keys, whatever the series holds elsewhere. The next event after a
// start decides the start; the one before a result decides the result.
func (s *Store) FeedToolNeighbour(ctx context.Context, budget *FeedBudget, conversationID string, series FeedToolSeries, seq, above, through uint64, before bool) (*FeedEvent, error) {
	if !series.Complete() {
		return nil, errors.New("a tool series needs a tool id, role, generation and execution")
	}
	low, high := max(seq, above), through
	if before {
		low, high = above, min(seq-1, through)
	}
	if seq == 0 && before || low >= high {
		return nil, nil
	}
	filter := append(toolSeriesFilter(conversationID, series), bson.E{Key: "seq", Value: seqRange(low, high)})
	return s.feedFindOne(ctx, budget, filter, before, feedToolIndex)
}

// FeedToolEvents reads the series events of the page's tool ids at once,
// in seq order, keeping those in (above, through]: at most limit, or none
// and more when the ids have more series events than that in the whole
// journal; the caller then resolves its tools with FeedToolNeighbour, to
// the same result. The read is the bare prefix of the index (limit+1 keys
// at most, events outside the range counted too); the range and the
// series are applied by the caller. Only the fields that prove a pairing
// are read (feedToolProof); FeedEventsAt reads the bodies the answer
// needs.
func (s *Store) FeedToolEvents(ctx context.Context, budget *FeedBudget, conversationID string, toolIDs []string, above, through uint64, limit int) ([]FeedEvent, bool, error) {
	if len(toolIDs) == 0 {
		return nil, false, nil
	}
	filter := append(bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "data.tool_id", Value: bson.M{"$in": toolIDs}}}, feedToolSeriesFilter()...)
	events, err := s.feedFind(ctx, budget, filter, nil, limit+1, feedToolIndex, feedToolProof)
	if err != nil {
		return nil, false, err
	}
	if len(events) > limit {
		return nil, true, nil
	}
	events = slices.DeleteFunc(events, func(event FeedEvent) bool { return event.Seq <= above || event.Seq > through })
	sortFeedEvents(events)
	return events, false, nil
}

// feedToolProof are the fields of a tool event that prove its pairing.
var feedToolProof = bson.D{{Key: "conversation_id", Value: 1}, {Key: "seq", Value: 1}, {Key: "at", Value: 1}, {Key: "type", Value: 1},
	{Key: "role", Value: 1}, {Key: "generation", Value: 1}, {Key: "execution_id", Value: 1}, {Key: "turn_id", Value: 1},
	{Key: "data.tool_id", Value: 1}, {Key: "data.phase", Value: 1}}

// The closing facts the feed looks for after a tool's start.
type FeedClosing int

const (
	// The role's process ended (agent.status in an ending state).
	FeedClosingProcessEnded FeedClosing = iota
	// A new process of the role started (agent.process).
	FeedClosingNewProcess
	// The conversation ended (conversation.status failed or stopped).
	FeedClosingConversationEnded
	// The role's output was lost (agent.output_gap).
	FeedClosingOutputGap
)

// processEndedStates are the agent.status states of a process that ended,
// as the web reads them (projectFeed.ts). idle is a stopped process
// (AgentIdle); a live process between turns is ready, so a background tool
// is closed by its process going idle, never by a turn's end alone.
var processEndedStates = bson.A{"exited", "idle", "unavailable", "restarting", "stopped"}

// FeedClosingEvent is the first closing fact of a kind after seq, through
// through: one seek per closing value, whatever the events between. Each
// query names one type, as an $in narrower than the index's filter would
// not use it.
func (s *Store) FeedClosingEvent(ctx context.Context, budget *FeedBudget, conversationID string, closing FeedClosing, role conversation.Role, seq, through uint64) (*FeedEvent, error) {
	if closing == FeedClosingConversationEnded {
		var first *FeedEvent
		for _, eventType := range []string{conversation.EventConversationStatus, legacyPairStatus} {
			event, err := s.feedFindOne(ctx, budget, bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "type", Value: eventType}, {Key: "role", Value: nil},
				{Key: "data.state", Value: nil}, {Key: "data.status", Value: bson.M{"$in": bson.A{string(conversation.StatusFailed), string(conversation.StatusStopped)}}},
				{Key: "seq", Value: bson.M{"$gt": int64(seq), "$lte": int64(through)}}}, false, feedClosingIndex)
			if err != nil {
				return nil, err
			}
			if event != nil && (first == nil || event.Seq < first.Seq) {
				first = event
			}
		}
		return first, nil
	}
	filter := bson.D{{Key: "conversation_id", Value: conversationID}}
	switch closing {
	case FeedClosingProcessEnded:
		filter = append(filter, bson.E{Key: "type", Value: conversation.EventAgentStatus}, bson.E{Key: "role", Value: string(role)},
			bson.E{Key: "data.state", Value: bson.M{"$in": processEndedStates}}, bson.E{Key: "data.status", Value: nil})
	case FeedClosingNewProcess:
		filter = append(filter, bson.E{Key: "type", Value: conversation.EventAgentProcess}, bson.E{Key: "role", Value: string(role)},
			bson.E{Key: "data.state", Value: nil}, bson.E{Key: "data.status", Value: nil})
	case FeedClosingOutputGap:
		filter = append(filter, bson.E{Key: "type", Value: conversation.EventAgentOutputGap}, bson.E{Key: "role", Value: string(role)},
			bson.E{Key: "data.state", Value: nil}, bson.E{Key: "data.status", Value: nil})
	default:
		return nil, errors.New("unknown feed closing")
	}
	filter = append(filter, bson.E{Key: "seq", Value: bson.M{"$gt": int64(seq), "$lte": int64(through)}})
	return s.feedFindOne(ctx, budget, filter, false, feedClosingIndex)
}

// FeedTurnEvent is the first (or the latest) event of a turn of one type
// (agent.turn or agent.todo) in (above, through], with data.phase when
// phase is not empty: one seek (a turn has one start and one end).
func (s *Store) FeedTurnEvent(ctx context.Context, budget *FeedBudget, conversationID string, scope FeedTurnScope, eventType, phase string, above, through uint64, latest bool) (*FeedEvent, error) {
	filter := append(turnScopeFilter(conversationID, scope), bson.E{Key: "type", Value: eventType}, bson.E{Key: "seq", Value: seqRange(above, through)})
	if phase != "" {
		filter = append(filter, bson.E{Key: "data.phase", Value: phase})
	}
	return s.feedFindOne(ctx, budget, filter, latest, feedTurnIndex)
}

func turnScopeFilter(conversationID string, scope FeedTurnScope) bson.D {
	return bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "role", Value: string(scope.Role)}, {Key: "generation", Value: scope.Generation},
		{Key: "execution_id", Value: scope.ExecutionID}, {Key: "turn_id", Value: scope.TurnID}}
}

func toolSeriesFilter(conversationID string, series FeedToolSeries) bson.D {
	return append(bson.D{{Key: "conversation_id", Value: conversationID}, {Key: "data.tool_id", Value: series.ToolID}, {Key: "role", Value: string(series.Role)},
		{Key: "generation", Value: series.Generation}, {Key: "execution_id", Value: series.ExecutionID}}, feedToolSeriesFilter()...)
}

func seqRange(above, through uint64) bson.M {
	return bson.M{"$gt": int64(above), "$lte": int64(through)}
}

func inTypes(types []string) any {
	if len(types) == 1 {
		return types[0]
	}
	values := bson.A{}
	for _, value := range types {
		values = append(values, value)
	}
	return bson.M{"$in": values}
}

func (s *Store) feedFindOne(ctx context.Context, budget *FeedBudget, filter bson.D, latest bool, index string) (*FeedEvent, error) {
	order := 1
	if latest {
		order = -1
	}
	events, err := s.feedFind(ctx, budget, filter, bson.D{{Key: "seq", Value: order}}, 1, index, nil)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}

// feedQuery is one read of the feed, as tests see it (Store.feedTrace).
type feedQuery struct {
	filter     bson.D
	sort       bson.D
	limit      int
	hint       string
	projection bson.D
}

// feedFind reads at most limit documents (never an unbounded find) in
// batches sized to the budget left, as readEventPage does: each document
// is counted as stored before it is decoded, and one that does not fit
// stops the read with ErrFeedBudget.
func (s *Store) feedFind(ctx context.Context, budget *FeedBudget, filter, sort bson.D, limit int, hint string, projection bson.D) ([]FeedEvent, error) {
	if limit <= 0 {
		return nil, errors.New("a feed read needs a positive limit")
	}
	if budget == nil {
		return nil, errors.New("a feed read needs a budget")
	}
	if s.feedTrace != nil {
		s.feedTrace(feedQuery{filter: filter, sort: sort, limit: limit, hint: hint, projection: projection})
	}
	opts := options.Find().SetLimit(int64(limit)).SetHint(hint).SetBatchSize(int32(min(firstEventBatch, limit)))
	if sort != nil {
		opts.SetSort(sort)
	}
	if projection != nil {
		opts.SetProjection(projection)
	}
	cursor, err := s.database.Collection(ConversationEventsCollection).Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	events, total := []FeedEvent{}, 0
	for {
		if len(events) > 0 && cursor.RemainingBatchLength() == 0 {
			fits := budget.left/(total/len(events)) + 1
			cursor.SetBatchSize(int32(max(1, min(fits, eventBatchGrowth*len(events), limit-len(events)))))
		}
		if !cursor.Next(ctx) {
			break
		}
		size := len(cursor.Current)
		if size > budget.left {
			return events, ErrFeedBudget
		}
		budget.left -= size
		total += size
		var document conversationEventDocument
		if err := cursor.Decode(&document); err != nil {
			return nil, err
		}
		events = append(events, FeedEvent{Event: document.Event, Bytes: size})
	}
	return events, cursor.Err()
}

func sortFeedEvents(events []FeedEvent) {
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && events[j].Seq < events[j-1].Seq; j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}
