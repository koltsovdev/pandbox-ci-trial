package mobilefeed

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// These are targets, independent of the wire limits. A first large row
// always fits by itself. Never cover an origin we could not finish.
const (
	pageRows  = 50
	pageBytes = 256 << 10
	// Of a page around a sequence: how many rows before it are wanted, and the
	// part of the page they may fill (a divisor), so that the rows after it,
	// which the reader came for, have the rest.
	olderRows  = 5
	olderShare = 4
	windowSize = 100
	maxEvents  = 500
)

type batch struct {
	items map[string]v.FeedItem
	bytes int
	limit int // of bytes; below pageBytes also for a first large row
}

func newBatch() *batch { return &batch{items: make(map[string]v.FeedItem), limit: pageBytes} }
func (b *batch) add(i *v.FeedItem) (bool, error) {
	if i == nil {
		return true, nil
	}
	if _, ok := b.items[i.ID]; ok {
		return true, nil
	}
	data, err := json.Marshal(i)
	if err != nil || len(data) > v.FeedItemBytes {
		return false, ErrBudget
	}
	if (len(b.items) > 0 || b.limit < pageBytes) && (b.bytes+len(data)+1 > b.limit || len(b.items) >= pageRows) {
		return false, nil
	}
	b.bytes += len(data) + 1
	b.items[i.ID] = *i
	return true, nil
}
func (b *batch) full() bool { return len(b.items) >= pageRows || b.bytes >= b.limit }
func (b *batch) sorted() []v.FeedItem {
	items := make([]v.FeedItem, 0, len(b.items))
	for _, i := range b.items {
		items = append(items, i)
	}
	slices.SortFunc(items, func(a, b v.FeedItem) int {
		if a.OriginSeq == b.OriginSeq {
			return cmp.Compare(a.ID, b.ID)
		}
		return cmp.Compare(a.OriginSeq, b.OriginSeq)
	})
	return items
}

func (r *read) project(e Event, changes bool) (*v.FeedItem, error) {
	switch e.Type {
	case c.EventUserQuestion:
		return r.question(numberField(e.Data, "question_id"))
	case c.EventMessage, c.EventUserInput, c.EventSandboxMessage:
		return r.message(str(e.Data, "message_id"))
	case c.EventMessageEdited, c.EventMessageSending, c.EventMessageDelivered, c.EventMessageRequeued, c.EventMessageUnknown, c.EventMessageDropped:
		if !changes {
			return nil, nil
		}
		return r.message(str(e.Data, "message_id"))
	case c.EventAgentTool:
		i, _, err := r.tool(e, changes)
		return i, err
	case c.EventAgentTodo:
		return r.plan(e)
	case c.EventAgentTurn:
		if str(e.Data, "phase") == "started" {
			return r.plan(e)
		}
	}
	return single(e), nil
}

// Reserve room for the seeks that prove the first origin even if the
// remainder of this window contains large tool outputs.
func (r *read) window(lo, hi uint64, n int, descending bool) ([]Event, error) {
	if r.outOfTime() {
		return nil, ErrBudget
	}
	size := min(windowBytes, r.budget.Left())
	budget := NewBudget(size)
	events, err := r.store.FeedWindow(r.ctx, budget, r.id, lo, hi, n, descending)
	r.budget.Spend(size - budget.Left())
	if len(events) > 0 && errors.Is(err, ErrBudget) {
		err = nil
	}
	if err == nil && len(events) == 0 && hi > lo {
		return nil, ErrBudget
	}
	r.windowTools = make(map[ToolSeries][]*Event)
	for n := range events {
		e := &events[n]
		if e.Type == c.EventAgentTool && (e.Data["phase"] == "started" || e.Data["phase"] == "completed") {
			s := series(*e)
			r.windowTools[s] = append(r.windowTools[s], e)
		}
	}
	return events, err
}

func (r *read) page(lo, hi uint64, descending, tail bool) (any, error) {
	start := lo + 1
	if descending {
		start = hi + 1
	}
	p := v.FeedPage{Schema: v.FeedSchema, Floor: r.floor, Through: r.through, Range: v.FeedRange{FromSeq: start, ThroughSeq: start - 1}}
	b := newBatch()
	err := r.extend(&p, b, lo, hi, descending, maxEvents, pageRows)
	if err != nil {
		return nil, err
	}
	r.finishPage(&p, b, tail, !descending)
	return p, nil
}

func (r *read) finishPage(p *v.FeedPage, b *batch, tail, forward bool) {
	p.Items = b.sorted()
	if p.Range.FromSeq > r.floor+1 {
		p.Before = position{seq: p.Range.FromSeq}.encode(r.id, "before")
	}
	if forward && p.Range.ThroughSeq < r.through {
		p.After = position{seq: p.Range.ThroughSeq}.encode(r.id, "after")
	}
	if tail {
		p.Changes = position{seq: r.through}.encode(r.id, "changes")
	}
}

func (r *read) extend(p *v.FeedPage, b *batch, lo, hi uint64, desc bool, eventsLeft, rows int) error {
	err := r.scan(func() error {
		return r.scanPage(p, b, lo, hi, desc, eventsLeft, rows)
	})
	if errors.Is(err, ErrBudget) && p.Range.FromSeq <= p.Range.ThroughSeq {
		return nil
	}
	return err
}

func (r *read) scanPage(p *v.FeedPage, b *batch, lo, hi uint64, desc bool, eventsLeft, rows int) error {
	for eventsLeft > 0 && hi > lo && !b.full() && len(b.items) < rows {
		events, err := r.window(lo, hi, min(eventsLeft, windowSize), desc)
		if err != nil {
			return err
		}
		for _, e := range events {
			if r.outOfTime() {
				return ErrBudget
			}
			if desc && e.Seq != hi || !desc && e.Seq != lo+1 {
				return ErrBudget
			}
			i, err := r.project(e, false)
			if err != nil {
				return err
			}
			if i != nil && i.OriginSeq == e.Seq {
				added, err := b.add(i)
				if err != nil {
					return err
				}
				if !added {
					return nil
				}
			}
			if desc {
				hi = e.Seq - 1
				p.Range.FromSeq = e.Seq
			} else {
				lo = e.Seq
				p.Range.ThroughSeq = e.Seq
			}
			eventsLeft--
			if b.full() || len(b.items) >= rows {
				return nil
			}
		}
	}
	return nil
}

func (r *read) aroundQuestion(n int64) (any, error) {
	card, err := r.question(n)
	if err != nil {
		return nil, err
	}
	if card == nil {
		return nil, c.ErrNotFound
	}
	return r.around(card.OriginSeq, card, pageRows/2-1, 1)
}

// aroundSeq is the page around a published sequence, whether a row begins
// there or not. One that is removed already gives the earliest retained page.
func (r *read) aroundSeq(seq uint64) (any, error) {
	if seq > r.through {
		return nil, ErrPosition
	}
	if seq <= r.floor {
		return r.page(r.floor, r.through, false, false)
	}
	events, err := r.store.FeedEventsAt(r.ctx, r.budget, r.id, []uint64{seq})
	if err != nil {
		return nil, err
	}
	if len(events) != 1 {
		return nil, ErrBudget
	}
	item, err := r.project(events[0], false)
	if err != nil {
		return nil, err
	}
	if item != nil && item.OriginSeq != seq {
		item = nil
	}
	return r.around(seq, item, olderRows, olderShare)
}

// around is the page with the origin seq, whose row is item, if it has one.
// Anchor before spending the remaining budget on adjacent origins: first up to
// older rows before it in a part (1/share) of what is left, then those after.
func (r *read) around(seq uint64, item *v.FeedItem, older, share int) (any, error) {
	b := newBatch()
	if _, err := b.add(item); err != nil {
		return nil, err
	}
	p := v.FeedPage{Schema: v.FeedSchema, Floor: r.floor, Through: r.through, Range: v.FeedRange{FromSeq: seq, ThroughSeq: seq}}
	b.limit = b.bytes + (pageBytes-b.bytes)/share
	if err := r.extend(&p, b, r.floor, seq-1, true, maxEvents/2, len(b.items)+older); err != nil {
		return nil, err
	}
	b.limit = pageBytes
	if err := r.extend(&p, b, seq, r.through, false, maxEvents/2, pageRows); err != nil {
		return nil, err
	}
	r.finishPage(&p, b, false, true)
	return p, nil
}
