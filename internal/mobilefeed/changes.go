package mobilefeed

import (
	"errors"
	"fmt"
	"slices"
	"strconv"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// ProcessEndedStates are the process boundaries used by both the indexed
// forward seek and changes. Idle is stopped. A live process between turns
// is ready and can still have a running background command.
var ProcessEndedStates = []string{"exited", "idle", "unavailable", "restarting", "stopped"}

func (r *read) changes(start position, open []string) (any, error) {
	if len(open) > v.FeedOpenMax {
		return nil, c.ErrInvalidInput
	}
	if start.offset > start.seq || start.seq == r.through && start.offset != 0 {
		return nil, ErrCursor
	}
	b := newBatch()
	p := start
	reserve := 0
	if len(open) > 0 {
		reserve = openProofReserve
		r.budget.Spend(reserve)
	}
	err := r.scan(func() error { return r.advance(&p, b) })
	r.budget.left += reserve
	if err != nil && (!errors.Is(err, ErrBudget) || p == start) {
		return nil, err
	}
	checks, err := r.checkOpen(open, b)
	if err != nil {
		return nil, err
	}
	return v.FeedChanges{Schema: v.FeedSchema, Floor: r.floor, Through: r.through,
		Items: b.sorted(), Liveness: checks, Next: p.encode(r.id, "changes"), More: p.seq < r.through}, nil
}

// seq is the last fully served source event. While visiting the effects
// of seq+1, offset is the highest earlier origin still to check.
func (r *read) advance(p *position, b *batch) error {
	remaining := maxEvents
	for p.seq < r.through && remaining > 0 && !b.full() {
		n := min(windowSize, remaining)
		if p.offset != 0 {
			n = 1 // Resume the closing event without rereading the following bodies.
		}
		events, err := r.window(p.seq, r.through, n, false)
		if err != nil {
			return err
		}
		for _, e := range events {
			if r.outOfTime() || e.Seq != p.seq+1 {
				return ErrBudget
			}
			if p.offset == 0 {
				if err = r.direct(e, b); err != nil {
					return err
				}
				if closesTools(e) {
					p.offset = e.Seq - 1
				}
			} else if !closesTools(e) {
				return ErrCursor
			}
			remaining--
			if p.offset > r.floor {
				if err = r.visitStarts(e, p, b, &remaining); err != nil {
					return err
				}
				if p.offset > r.floor {
					return nil
				}
			}
			*p = position{seq: e.Seq}
			if remaining <= 0 || b.full() {
				return nil
			}
		}
	}
	return nil
}

func (r *read) direct(e Event, b *batch) error {
	i, err := r.project(e, true)
	if err != nil {
		return err
	}
	// A new start also revises a preceding start of the same series.
	// Both are small previews. If the pair does not fit, leave the cursor
	// before the start and serve it again in full on the following read.
	if e.Type == c.EventAgentTool && str(e.Data, "phase") == "started" {
		prev, err := r.neighbour(e, true)
		if err != nil {
			return err
		}
		if prev != nil && str(prev.Data, "phase") == "started" {
			old, _, err := r.toolPair(*prev, nil, &e, v.IncompleteToolIDReused)
			if err != nil {
				return err
			}
			if ok, err := b.add(old); err != nil {
				return err
			} else if !ok {
				return ErrBudget
			}
		}
	}
	ok, err := b.add(i)
	if err != nil {
		return err
	}
	if !ok {
		return ErrBudget
	}
	return nil
}

func closesTools(e Event) bool {
	switch e.ForConversations().Type {
	case c.EventAgentTurn:
		return e.Agent != "codex" && str(e.Data, "phase") == "completed"
	case c.EventAgentProcess:
		return e.Generation > 1
	case c.EventAgentOutputGap:
		return true
	case c.EventAgentStatus:
		return slices.Contains(ProcessEndedStates, str(e.Data, "state"))
	case c.EventConversationStatus:
		return str(e.Data, "status") == "failed" || str(e.Data, "status") == "stopped"
	}
	return false
}

// On a continuation, recover which roles already crossed a process end
// with one indexed seek per role. A solo conversation never waits for a peer.
func (r *read) closingRoles(end Event, offset uint64) (map[c.Role]bool, error) {
	if end.ForConversations().Type != c.EventConversationStatus {
		return map[c.Role]bool{end.Role: true}, nil
	}
	roles, err := r.store.FeedRoles(r.ctx, r.id)
	if err != nil {
		return nil, err
	}
	active := make(map[c.Role]bool, len(roles))
	for _, role := range roles {
		if offset < end.Seq-1 {
			closed, err := r.store.FeedClosingEvent(r.ctx, r.budget, r.id, ClosingProcessEnded, role, offset, end.Seq-1)
			if err != nil {
				return nil, err
			}
			if closed != nil {
				continue
			}
		}
		active[role] = true
	}
	return active, nil
}

// Scan backward in bounded, body-free windows. Most tools in a turn
// already have a result in the same window and need no further seek.
func (r *read) visitStarts(end Event, p *position, b *batch, remaining *int) error {
	seen := make(map[ToolSeries]bool)
	turn := end.Type == c.EventAgentTurn
	roles, err := r.closingRoles(end, p.offset)
	if err != nil {
		return err
	}
	if len(roles) == 0 {
		p.offset = 0
		return nil
	}
	for p.offset > r.floor && *remaining > 0 && !b.full() {
		if r.outOfTime() {
			return ErrBudget
		}
		events, err := r.store.FeedToolWindow(r.ctx, r.budget, r.id, r.floor, p.offset, min(*remaining, windowSize))
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return ErrBudget
		}
		for _, e := range events {
			if r.outOfTime() || e.Seq != p.offset {
				return ErrBudget
			}
			// A previous gap already revised earlier starts for this role.
			// It did not end them: a later process stop must still reach them.
			if e.Type == c.EventAgentStatus && closesTools(e) ||
				end.Type == c.EventAgentOutputGap && e.Type == c.EventAgentOutputGap ||
				turn && e.Type == c.EventAgentTurn && scope(e) == scope(end) && str(e.Data, "phase") == "started" {
				delete(roles, e.Role)
				if len(roles) == 0 {
					p.offset = 0
					return nil
				}
			}
			if e.Type == c.EventAgentTool && roles[e.Role] {
				s := series(e)
				phase := str(e.Data, "phase")
				if phase == "started" && s.Complete() && !seen[s] && (!turn || scope(e) == scope(end)) {
					if err := r.closedBy(e, end, b); err != nil {
						return err
					}
				}
				if phase == "started" || phase == "completed" {
					seen[s] = true
				}
			}
			*remaining--
			p.offset--
			if b.full() {
				return nil
			}
		}
	}
	return nil
}

func (r *read) closedBy(start, end Event, b *batch) error {
	if next, err := r.neighbour(start, false); err != nil || next != nil {
		return err
	}
	closing, _, err := r.toolEnd(start)
	if err != nil || closing == nil || closing.Seq != end.Seq {
		return err
	}
	events, err := r.store.FeedEventsAt(r.ctx, r.budget, r.id, []uint64{start.Seq})
	if err != nil {
		return err
	}
	if len(events) != 1 {
		return ErrBudget
	}
	item, _, err := r.toolPair(events[0], nil, nil, "")
	if err != nil {
		return err
	}
	ok, err := b.add(item)
	if err != nil {
		return err
	}
	if !ok {
		return ErrBudget
	}
	return nil
}

func (r *read) checkOpen(ids []string, b *batch) ([]v.FeedLivenessUpdate, error) {
	updates := []v.FeedLivenessUpdate{}
	wanted := map[uint64]string{}
	seqs := []uint64{}
	for _, id := range ids {
		if len(id) < 3 || id[1] != ':' || (id[0] != 'e' && id[0] != 't') {
			continue
		}
		seq, err := strconv.ParseUint(id[2:], 10, 63)
		if err != nil || seq <= r.floor || seq > r.through || wanted[seq] != "" || id[2] == '0' {
			continue
		}
		if _, sent := b.items[id]; sent {
			continue
		}
		seqs = append(seqs, seq)
		wanted[seq] = id
	}
	if len(seqs) == 0 {
		return updates, nil
	}
	events, err := r.store.FeedOpenProofs(r.ctx, r.budget, r.id, seqs)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		if e.Type != c.EventAgentTool || str(e.Data, "phase") != "started" {
			continue
		}
		id := fmt.Sprintf("e:%d", e.Seq)
		outputGap := false
		if series(e).Complete() {
			id = fmt.Sprintf("t:%d", e.Seq)
			if next, err := r.store.FeedHasNextTool(r.ctx, r.budget, r.id, series(e), e.Seq, r.through); err != nil {
				return nil, err
			} else if next {
				continue
			}
			end, why, err := r.toolEnd(e)
			if err != nil {
				return nil, err
			}
			outputGap = why == v.IncompleteOutputGap
			if end != nil && !outputGap {
				continue
			}
		}
		if id == wanted[e.Seq] {
			updates = append(updates, v.FeedLivenessUpdate{ID: id, Liveness: *r.liveness(e, outputGap)})
		}
	}
	return updates, nil
}
