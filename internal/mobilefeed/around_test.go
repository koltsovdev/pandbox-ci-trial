package mobilefeed

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

func (j *journal) text(size int) *Event {
	return j.add(c.EventAgentText, map[string]any{"text": strings.Repeat("a", size)})
}

func (j *journal) around(t *testing.T, seq uint64) v.FeedPage {
	t.Helper()
	page := j.answer(t, Query{AroundSeq: seq}).(v.FeedPage)
	if page.Changes != "" {
		t.Fatalf("around %d: a live cursor", seq)
	}
	return page
}

// origins are the sequences of a page's rows before, at and after seq.
func origins(page v.FeedPage, seq uint64) (before, at, after []uint64) {
	for _, item := range page.Items {
		switch {
		case item.OriginSeq < seq:
			before = append(before, item.OriginSeq)
		case item.OriginSeq == seq:
			at = append(at, item.OriginSeq)
		default:
			after = append(after, item.OriginSeq)
		}
	}
	return before, at, after
}

// From any place of a long conversation, the page covers it with its row, has
// at most five rows before it, and leads to the tail and to the floor with
// the rows an ordinary reading gives, none missing and none twice.
func TestFeedAroundAnyPlace(t *testing.T) {
	var j journal
	rng := rand.New(rand.NewPCG(4, 2))
	for n := range 500 {
		id := fmt.Sprint(rng.IntN(9))
		switch rng.IntN(6) {
		case 0, 1:
			j.tool(id, "started")
		case 2:
			j.tool(id, "completed").Data["output"] = strings.Repeat("o", rng.IntN(20_000))
		case 3:
			j.add(c.EventAgentStream, map[string]any{"state": "attached"})
		default:
			j.text(1 + 40*n%7000)
		}
	}
	j.floor = 30
	whole := j.backwards(t)
	rowAt := map[uint64]bool{}
	for _, item := range whole {
		rowAt[item.OriginSeq] = true
	}
	through := uint64(len(j.events))
	places := []uint64{j.floor + 1, j.floor + 2, through - 1, through}
	for seq := j.floor + 3; seq < through-1; seq += 11 {
		places = append(places, seq)
	}
	for _, seq := range places {
		page := j.around(t, seq)
		before, at, after := origins(page, seq)
		if page.Range.FromSeq > seq || page.Range.ThroughSeq < seq || (len(at) == 1) != rowAt[seq] || len(before) > olderRows {
			t.Fatalf("around %d: range %+v, rows %v %v %v", seq, page.Range, before, at, after)
		}
		if (page.Before == "") != (page.Range.FromSeq == j.floor+1) || (page.After == "") != (page.Range.ThroughSeq == through) {
			t.Fatalf("around %d: range %+v with cursors %q and %q", seq, page.Range, page.Before, page.After)
		}
		if len(before) < olderRows && page.Before != "" && seq-page.Range.FromSeq < 50 {
			t.Fatalf("around %d: only rows %v before it", seq, before)
		}
		rows := feedRows{}
		add := func(items []v.FeedItem) {
			for _, item := range items {
				if _, twice := rows[item.ID]; twice {
					t.Fatalf("around %d: %s came twice", seq, item.ID)
				}
			}
			rows.apply(t, items)
		}
		add(page.Items)
		for next := page; next.After != ""; {
			part := j.answer(t, Query{After: next.After}).(v.FeedPage)
			if part.Range.FromSeq != next.Range.ThroughSeq+1 || part.Range.ThroughSeq < part.Range.FromSeq {
				t.Fatalf("around %d: %+v after %+v", seq, part.Range, next.Range)
			}
			add(part.Items)
			next = part
		}
		for next := page; next.Before != ""; {
			part := j.answer(t, Query{Before: next.Before}).(v.FeedPage)
			if part.Range.ThroughSeq+1 != next.Range.FromSeq {
				t.Fatalf("around %d: %+v before %+v", seq, part.Range, next.Range)
			}
			add(part.Items)
			next = part
		}
		if !reflect.DeepEqual(rows, whole) {
			t.Fatalf("around %d: %d rows, the whole feed has %d", seq, len(rows), len(whole))
		}
	}
}

func TestFeedAroundTheEndsOfTheJournal(t *testing.T) {
	var j journal
	j.fails(t, Query{AroundSeq: 1}, ErrPosition)
	for range 20 {
		j.text(10)
	}
	j.fails(t, Query{AroundSeq: 21}, ErrPosition)
	j.floor = 8
	earliest := j.answer(t, Query{After: position{seq: 8}.encode("conv", "after")}).(v.FeedPage)
	for _, removed := range []uint64{1, 8} {
		if page := j.around(t, removed); !reflect.DeepEqual(page, earliest) || page.Before != "" || page.Range.FromSeq != 9 || len(page.Items) != 12 {
			t.Fatalf("around the removed %d: %+v", removed, page)
		}
	}
	j.floor = 20
	if page := j.around(t, 5); len(page.Items) != 0 || page.Range != (v.FeedRange{FromSeq: 21, ThroughSeq: 20}) || page.Before != "" || page.After != "" {
		t.Fatalf("nothing is retained: %+v", page)
	}
}

// The result of a tool has no row of its own: the page covers its sequence,
// and the row stays with the start.
func TestFeedAroundTheResultOfATool(t *testing.T) {
	var j journal
	j.text(10)
	j.tool("A", "started")
	for range 9 {
		j.text(10)
	}
	j.tool("A", "completed").Data["output"] = "ok"
	j.text(10)
	before, at, after := origins(j.around(t, 12), 12)
	if !slices.Equal(before, []uint64{7, 8, 9, 10, 11}) || at != nil || !slices.Equal(after, []uint64{13}) {
		t.Fatalf("rows %v, %v, %v", before, at, after)
	}
}

// Large rows before the place do not take the space of the rows after it, and
// a large row at the place is there, alone if it fills the page.
func TestFeedAroundKeepsSpaceForTheRowsAfter(t *testing.T) {
	for name, test := range map[string]struct {
		older, at, newer int // sizes; 0 at the place: an event without a row
		before, after    int // rows
	}{
		"small rows":                          {10, 10, 10, 5, 44},
		"large rows before":                   {100_000, 10, 1000, 0, 49},
		"large rows before, no row there":     {100_000, 0, 1000, 0, 50},
		"some of the rows before fit":         {30_000, 10, 1000, 2, 47},
		"a large row there":                   {1000, pageBytes + 1, 1000, 0, 0},
		"a row there that leaves some space":  {1000, pageBytes - 20_000, 1000, 3, 12},
		"large rows after, a large one there": {1000, 200_000, 100_000, 5, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var j journal
			for range 60 {
				j.text(test.older)
			}
			if test.at == 0 {
				j.add(c.EventAgentStream, map[string]any{"state": "attached"})
			} else {
				j.text(test.at)
			}
			for range 60 {
				j.text(test.newer)
			}
			page := j.around(t, 61)
			before, at, after := origins(page, 61)
			if len(before) != test.before || (len(at) == 1) != (test.at > 0) || len(after) != test.after || page.Before == "" || page.After == "" {
				t.Fatalf("%d rows before, %d there, %d after; want %d and %d", len(before), len(at), len(after), test.before, test.after)
			}
		})
	}
}
