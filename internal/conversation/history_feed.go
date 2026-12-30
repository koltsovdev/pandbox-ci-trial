package conversation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	HistoryPageLimit    = 40
	historyPageBytes    = 4 << 20
	historyContextLimit = 2 * HistoryPageLimit
)

type HistoryConversation struct {
	ID        string    `json:"id" bson:"_id"`
	Status    Status    `json:"status" bson:"status"`
	CreatedAt time.Time `json:"created_at" bson:"created_at"`
	Canonical bool      `json:"-" bson:"canonical"`
}

type HistoryQuery struct {
	Before       *uint64
	After        *uint64
	Limit        int
	ContextLimit int
}

func (q HistoryQuery) valid() bool {
	if q.Before != nil {
		return q.After == nil && *q.Before > 0 && *q.Before <= math.MaxInt64
	}
	return q.After == nil || *q.After <= math.MaxInt64
}

type HistoryWindow struct {
	Events           []Event
	Context          []Event // descending, immediately before Events
	Floor            uint64
	PublishedThrough uint64
}

type HistoryRepository interface {
	HistorySession(ctx context.Context, ownerID, id string) (string, error)
	ConversationsOn(ctx context.Context, ownerID, sessionID string) ([]HistoryConversation, error)
	ConversationHistoryWindow(ctx context.Context, id string, query HistoryQuery) (HistoryWindow, error)
}

// HistoryObservation describes only the returned window. Continuation is
// derived from bounded anchor placement, not a stored conversation marker.
type HistoryObservation struct {
	SessionID                          string
	FirstSeq, LastSeq, ContinuationSeq uint64
	ContinuationKind                   string
}

// add records one served event: the page's seq range and its newest
// continuation placement.
func (o *HistoryObservation) add(seq uint64, placement anchorplacement.HistoryPlacement) {
	if o.FirstSeq == 0 || seq < o.FirstSeq {
		o.FirstSeq = seq
	}
	o.LastSeq = max(o.LastSeq, seq)
	if placement.Part == anchorplacement.Continuation && seq > o.ContinuationSeq {
		o.ContinuationSeq, o.ContinuationKind = seq, string(placement.ChildPart)
	}
}

type HistoryPage struct {
	Observation      HistoryObservation                  `json:"-"`
	Events           []json.RawMessage                   `json:"events"`
	Anchors          []anchorplacement.Reference[Role]   `json:"anchors"`
	AnchorEdges      []anchorplacement.HistoryEdge[Role] `json:"anchor_edges,omitempty"`
	Floor            uint64                              `json:"floor"`
	PublishedThrough uint64                              `json:"published_through"`
	NextBefore       uint64                              `json:"next_before"`
	NextAfter        uint64                              `json:"next_after"`
	HasMore          bool                                `json:"has_more"`
}

func (s *Service) SessionConversations(ctx context.Context, ownerID, sessionID string) ([]HistoryConversation, error) {
	if _, err := s.sandboxes.Get(ctx, ownerID, sessionID); err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	items, err := s.repository.ConversationsOn(ctx, ownerID, sessionID)
	if err != nil {
		return nil, err
	}
	// The store orders by creation time. Keep that order within each group.
	slices.SortStableFunc(items, func(a, b HistoryConversation) int {
		switch {
		case a.Status.Terminal() == b.Status.Terminal():
			return 0
		case a.Status.Terminal():
			return 1
		default:
			return -1
		}
	})
	return items, nil
}

func (s *Service) History(ctx context.Context, ownerID, id string, query HistoryQuery) (HistoryPage, error) {
	if !query.valid() {
		return HistoryPage{}, ErrInvalidInput
	}
	sessionID, err := s.repository.HistorySession(ctx, ownerID, id)
	if err != nil {
		return HistoryPage{}, err
	}
	query.Limit = HistoryPageLimit
	query.ContextLimit = historyContextLimit
	window, err := s.repository.ConversationHistoryWindow(ctx, id, query)
	if err != nil {
		return HistoryPage{}, err
	}
	page, err := historyPage(window, query)
	if err == nil {
		page.Observation.SessionID = sessionID
	}
	return page, err
}

func historyPage(window HistoryWindow, query HistoryQuery) (HistoryPage, error) {
	page := HistoryPage{
		Events: []json.RawMessage{}, Floor: window.Floor, PublishedThrough: window.PublishedThrough,
		Anchors: []anchorplacement.Reference[Role]{},
	}
	placements := historyPlacements(window, query)
	included := make(map[uint64]struct{}, len(window.Events))
	references := make(map[uint64]anchorplacement.Reference[Role], len(window.Events))
	forward := query.After != nil
	cursor := window.PublishedThrough + 1
	if query.Before != nil {
		cursor = min(cursor, *query.Before)
	}
	if forward {
		cursor = max(*query.After, window.Floor)
	}
	total := 0
	var endSeq uint64
	var incoming uint64
	if len(window.Events) != 0 {
		oldest := window.Events[0].Seq
		if !forward {
			oldest = window.Events[len(window.Events)-1].Seq
		}
		incoming = max(oldest-1, window.Floor)
	}
	for i, event := range window.Events {
		if event.Seq <= window.Floor {
			continue
		}
		expected := cursor - 1
		if forward {
			expected = cursor + 1
		}
		if event.Seq != expected {
			return HistoryPage{}, ErrUnavailable
		}
		position := placements[event.Seq]
		if position.Placement.Inherited != "" {
			position.Placement.InheritedBefore = incoming
		}
		raw, err := json.Marshal(event.historyWire().withPlacement(position.Placement))
		if err != nil {
			return HistoryPage{}, err
		}
		if len(page.Events) != 0 && total+1+len(raw) > historyPageBytes {
			if !forward {
				// The page's incoming edge must follow its actual oldest
				// event, including when the byte limit cuts the window short.
				context := append(slices.Clone(window.Events[i:]), window.Context...)
				window.Context = context[:min(len(context), historyContextLimit)]
				window.Events = window.Events[:i]
				return historyPage(window, query)
			}
			break
		}
		page.Events = append(page.Events, raw)
		page.Observation.add(event.Seq, position.Placement)
		if event.Seq > endSeq {
			endSeq, page.AnchorEdges = event.Seq, position.Outgoing
		}
		included[event.Seq] = struct{}{}
		if position.Reference.Seq != 0 {
			references[position.Reference.Seq] = position.Reference
		}
		cursor, total = event.Seq, total+1+len(raw)
	}
	for seq, reference := range references {
		if _, onPage := included[seq]; !onPage {
			page.Anchors = append(page.Anchors, reference)
		}
	}
	slices.SortFunc(page.Anchors, func(a, b anchorplacement.Reference[Role]) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	if forward {
		page.NextAfter, page.HasMore = cursor, cursor < window.PublishedThrough
	} else {
		slices.Reverse(page.Events)
		page.NextBefore, page.NextAfter = cursor, window.PublishedThrough
		page.HasMore = cursor > window.Floor+1
	}
	if page.HasMore && len(page.Events) == 0 {
		return HistoryPage{}, ErrUnavailable
	}
	return page, nil
}

func (s *Service) HistoryFile(ctx context.Context, ownerID, id string, seq uint64) (string, []byte, error) {
	if seq == 0 || seq > math.MaxInt64 {
		return "", nil, ErrInvalidInput
	}
	sessionID, err := s.repository.HistorySession(ctx, ownerID, id)
	if err != nil {
		return "", nil, err
	}
	after := seq - 1
	window, err := s.repository.ConversationHistoryWindow(ctx, id, HistoryQuery{After: &after, Limit: 1})
	if err != nil {
		return "", nil, err
	}
	if seq <= window.Floor || len(window.Events) != 1 {
		return "", nil, ErrNotFound
	}
	event := window.Events[0]
	if event.Seq != seq || event.Type != EventAgentFileExport || event.FileExport == nil || event.FileExport.SessionID != sessionID {
		return "", nil, ErrNotFound
	}
	name, _ := event.Data["name"].(string)
	safeName := chatFileName(name)
	size, ok := historyInteger(event.Data["size"])
	if name == "" || safeName != name || !ok || size < 0 || size > session.MaxUploadBytes {
		return "", nil, ErrNotFound
	}
	content, err := s.ReadChatFileExport(ctx, ownerID, *event.FileExport, size)
	if errors.Is(err, ErrChatFileGone) || errors.Is(err, session.ErrInvalidInput) {
		return "", nil, ErrNotFound
	}
	return safeName, content, err
}
