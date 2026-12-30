// Package mobilefeed assembles mobile rows from the retained conversation journal.
package mobilefeed

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// read holds one fixed event interval. Only the live lookup budget survives a retention retry.
type read struct {
	ctx            context.Context
	store          Store
	budget         *Budget
	id             string
	floor, through uint64
	owner          string
	live           *liveBudget
	state          *conversation.Conversation
	windowTools    map[ToolSeries][]*Event
	messages       map[string]*v.FeedItem
	softDeadline   time.Time
}

// Store provides bounded reads. Only HistorySession authorizes access.
// A reader must establish ownership before using the remaining methods.
type Store interface {
	HistorySession(context.Context, string, string) (string, error)
	FeedReady() bool
	FeedBounds(context.Context, string) (uint64, uint64, error)
	FeedFloor(context.Context, string) (uint64, error)
	FeedWindow(context.Context, *Budget, string, uint64, uint64, int, bool) ([]Event, error)
	FeedRoles(context.Context, string) ([]conversation.Role, error)
	FeedToolWindow(context.Context, *Budget, string, uint64, uint64, int) ([]Event, error)
	FeedOpenProofs(context.Context, *Budget, string, []uint64) ([]Event, error)
	FeedEventsAt(context.Context, *Budget, string, []uint64) ([]Event, error)
	FeedMessageEvent(context.Context, *Budget, string, string, []string, uint64, uint64, bool) (*Event, error)
	FeedQuestionEvent(context.Context, *Budget, string, int64, uint64, uint64, bool) (*Event, error)
	FeedToolNeighbour(context.Context, *Budget, string, ToolSeries, uint64, uint64, uint64, bool) (*Event, error)
	FeedHasNextTool(context.Context, *Budget, string, ToolSeries, uint64, uint64) (bool, error)
	FeedClosingEvent(context.Context, *Budget, string, Closing, conversation.Role, uint64, uint64) (*Event, error)
	FeedTurnEvent(context.Context, *Budget, string, TurnScope, string, string, uint64, uint64, bool) (*Event, error)
}

// Event is an event as the feed read it, with the bytes the read
// spent on it.
type Event struct {
	conversation.Event
	Bytes int
}

// Budget is what one answer may still read from the journal, in bytes
// as stored; every read of the answer spends it. A read that would pass
// it stops before decoding the document and reports ErrBudget.
type Budget struct{ left int }

// NewBudget is a budget of bytes for one answer.
func NewBudget(bytes int) *Budget { return &Budget{left: bytes} }

// Left is what the answer may still read.
func (b *Budget) Left() int { return b.left }

// Spend accounts for a document before decoding it.
func (b *Budget) Spend(bytes int) bool {
	if bytes > b.left {
		return false
	}
	b.left -= bytes
	return true
}

// ErrBudget: a read stopped because the answer's budget is spent. A
// window returns the events read before it, in its order; every other
// read returns nothing, and proves nothing.
var ErrBudget = errors.New("the feed's read budget is spent")

// TurnScope names a turn: its role, process generation and execution,
// and the turn.
type TurnScope struct {
	Role        conversation.Role
	Generation  int
	ExecutionID string
	TurnID      string
}

// ToolSeries names a tool id's series: the agent.tool starts
// (phase started) and results (phase completed, failed ones included) of
// one tool id, role, process generation and execution, in seq order,
// whatever their turn. The feed pairs a start with the next event of its
// series and a result with the one before it (mobileview's tool rules).
// An event with an empty tool id, role or execution or no generation is in
// no series: the feed shows it alone (legacy_scope). An agent.tool event of
// another phase is in no series either: it is neither a start nor a
// result, and its neighbours see through it.
type ToolSeries struct {
	ToolID      string
	Role        conversation.Role
	Generation  int
	ExecutionID string
}

// Complete reports a series the feed can pair in.
func (series ToolSeries) Complete() bool {
	return series.ToolID != "" && series.Role != "" && series.Generation > 0 && series.ExecutionID != ""
}

// The closing facts the feed looks for after a tool's start.
type Closing int

const (
	// The role's process ended (agent.status in an ending state).
	ClosingProcessEnded Closing = iota
	// A new process of the role started (agent.process).
	ClosingNewProcess
	// The conversation ended (conversation.status failed or stopped).
	ClosingConversationEnded
	// The role's output was lost (agent.output_gap).
	ClosingOutputGap
)
