package mobilefeed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// Reader serves a single owner-scoped read, including any continuation.
// Live inspects the local runner only when a tool needs a liveness check.
type Reader struct {
	Store Store
	Live  func(context.Context, string, string) *c.Conversation
}

type Query struct {
	Before, After        string
	AroundQuestion       int64
	AroundSeq            uint64
	Changes              bool
	Open                 []string
	ToolOrigin, Revision uint64
	Cursor               string
}

const (
	readBytes        = 64 << 20
	softReadLimit    = 2500 * time.Millisecond
	hardReadLimit    = 4 * time.Second
	liveCheckLimit   = 100 * time.Millisecond
	maxLiveAttempts  = 2
	windowBytes      = 16 << 20
	openProofReserve = 2 << 20
)

// ErrIndexesPending distinguishes startup from an unavailable journal.
var ErrIndexesPending = fmt.Errorf("feed indexes are not ready: %w", c.ErrUnavailable)

// The soft deadline also interrupts a blocked journal seek. The parent
// context remains available for liveness checks and the retention fence.
func (r *read) scan(work func() error) error {
	if r.softDeadline.IsZero() {
		return work()
	}
	parent := r.ctx
	ctx, cancel := context.WithDeadlineCause(parent, r.softDeadline, ErrBudget)
	defer cancel()
	r.ctx = ctx
	defer func() { r.ctx = parent }()
	err := work()
	if err != nil && (context.Cause(ctx) == ErrBudget || errors.Is(err, ErrBudget) && r.outOfTime()) {
		// A partial page can still be served. If nothing fits, preserve
		// the timeout for diagnostics alongside the budget sentinel.
		return errors.Join(ErrBudget, context.DeadlineExceeded)
	}
	return err
}

// Stop between origins as well, even when the window is already in memory.
func (r *read) outOfTime() bool {
	return !r.softDeadline.IsZero() && !time.Now().Before(r.softDeadline)
}

// Read returns the exact JSON body, including the newline counted in the limit.
func (b Reader) Read(ctx context.Context, owner, id string, q Query) ([]byte, error) {
	answer, err := b.read(ctx, owner, id, q)
	if err != nil {
		return nil, err
	}
	return encodeAnswer(answer)
}

func encodeAnswer(answer any) ([]byte, error) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(answer); err != nil || body.Len() > v.FeedAnswerBytes {
		return nil, ErrBudget
	}
	return body.Bytes(), nil
}

func (b Reader) read(ctx context.Context, owner, id string, q Query) (any, error) {
	softDeadline := time.Now().Add(softReadLimit)
	ctx, cancel := context.WithTimeout(ctx, hardReadLimit)
	defer cancel()
	if b.Store == nil {
		return nil, c.ErrUnavailable
	}
	if _, err := b.Store.HistorySession(ctx, owner, id); err != nil {
		return nil, err
	}
	if !b.Store.FeedReady() {
		return nil, ErrIndexesPending
	}
	// A retention retry needs a fresh snapshot but shares the live lookup budget.
	live := &liveBudget{parent: ctx, lookup: b.Live}
	for range 2 {
		floor, through, err := b.Store.FeedBounds(ctx, id)
		if err != nil {
			return nil, err
		}
		r := &read{
			ctx: ctx, store: b.Store, owner: owner, id: id, floor: floor, through: through,
			budget: NewBudget(readBytes), softDeadline: softDeadline, live: live,
		}
		answer, readErr := r.answer(q)
		// The retention writer publishes the floor before removing events.
		// Discard even a partial proof if retention advanced under this read.
		current, err := b.Store.FeedFloor(ctx, id)
		if err != nil {
			return nil, err
		}
		if current != floor {
			continue
		}
		return answer, readErr
	}
	return nil, c.ErrUnavailable
}

func (r *read) answer(q Query) (any, error) {
	if q.ToolOrigin > 0 {
		return r.detail(q)
	}
	if q.AroundQuestion != 0 {
		return r.aroundQuestion(q.AroundQuestion)
	}
	if q.AroundSeq != 0 {
		return r.aroundSeq(q.AroundSeq)
	}
	purpose, value := "tail", ""
	switch {
	case q.Changes:
		purpose, value = "changes", q.After
	case q.After != "":
		purpose, value = "after", q.After
	case q.Before != "":
		purpose, value = "before", q.Before
	}
	pos := position{seq: r.through}
	if purpose != "tail" {
		p, version, err := decode(r.id, purpose, value)
		if err != nil {
			return nil, err
		}
		if version != v.FeedSchema {
			return r.reset(v.FeedResetSchema), nil
		}
		if p.seq > r.through || purpose != "changes" && p.offset != 0 {
			return nil, ErrCursor
		}
		if p.seq < r.floor || purpose == "before" && p.seq <= r.floor+1 {
			return r.reset(v.FeedResetBelowFloor), nil
		}
		pos = p
	}
	switch purpose {
	case "changes":
		return r.changes(pos, q.Open)
	case "after":
		return r.page(pos.seq, r.through, false, false)
	case "before":
		return r.page(r.floor, pos.seq-1, true, false)
	default:
		return r.page(r.floor, r.through, true, true)
	}
}

func (r *read) reset(reason string) v.FeedReset {
	return v.FeedReset{Schema: v.FeedSchema, Floor: r.floor, Reset: v.FeedGap{ReasonCode: reason}}
}

func (r *read) detail(q Query) (any, error) {
	if q.ToolOrigin <= r.floor || q.ToolOrigin > r.through {
		return nil, c.ErrNotFound
	}
	purpose := fmt.Sprintf("tool/%d/%d", q.ToolOrigin, q.Revision)
	offset := 0
	if q.Cursor != "" {
		p, version, err := decode(r.id, purpose, q.Cursor)
		if err != nil || version != v.FeedSchema || p.seq != q.ToolOrigin || p.offset == 0 || p.offset > readBytes {
			return nil, ErrCursor
		}
		offset = int(p.offset)
	}
	events, err := r.store.FeedEventsAt(r.ctx, r.budget, r.id, []uint64{q.ToolOrigin})
	if err != nil {
		return nil, err
	}
	if len(events) != 1 {
		return nil, c.ErrNotFound
	}
	item, detail, err := r.tool(events[0], false)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, c.ErrNotFound
	}
	if item.Rev != q.Revision || item.State == v.FeedToolOpen {
		return nil, ErrStale
	}
	if err = chunk(detail, offset, r.id, purpose); err != nil {
		return nil, err
	}
	return detail, nil
}

// Split in input-then-output order. Empty recorded fields appear once,
// even when the preceding field exactly filled a chunk.
func chunk(d *v.FeedToolDetail, offset int, id, purpose string) error {
	remaining := v.FeedToolChunkBytes
	skip := offset
	total, consumed := 0, offset
	blocked := false
	for _, field := range []**string{&d.Input, &d.Output} {
		if *field == nil {
			continue
		}
		s := **field
		total += len(s)
		*field = nil
		if blocked {
			continue
		}
		if skip > 0 && skip >= len(s) {
			skip -= len(s)
			continue
		}
		if skip > 0 && !utf8.RuneStart(s[skip]) {
			return ErrCursor
		}
		part, more := cut(s[skip:], remaining)
		skip = 0
		if part != "" || !more {
			*field = &part
		}
		remaining -= len(part)
		consumed += len(part)
		blocked = more
	}
	if offset > 0 && offset >= total {
		return ErrCursor
	}
	if consumed < total {
		d.Next = position{seq: d.OriginSeq, offset: uint64(consumed)}.encode(id, purpose)
	}
	return nil
}
