package mobilefeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

func (j *journal) tool(id, phase string) *Event {
	return j.add(c.EventAgentTool, map[string]any{"name": "bash", "phase": phase, "tool_id": id})
}

func (j *journal) answer(t *testing.T, q Query) any {
	t.Helper()
	result, err := (Reader{Store: j}).read(t.Context(), "owner", "conv", q)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (j *journal) fails(t *testing.T, q Query, want error) {
	t.Helper()
	_, err := (Reader{Store: j}).read(t.Context(), "owner", "conv", q)
	if !errors.Is(err, want) {
		t.Fatalf("%+v: %v, want %v", q, err, want)
	}
}

func TestFeedToolDetail(t *testing.T) {
	var j journal
	input := strings.Repeat("a", v.FeedToolChunkBytes-1) + "😀"
	output := strings.Repeat("中", v.FeedToolChunkBytes/3+1)
	start := j.tool("A", "started")
	start.Data["input"] = input
	start.Data["private"] = "DO_NOT_EXPORT"
	j.fails(t, Query{ToolOrigin: 1, Revision: 1}, ErrStale)
	j.add(c.EventAgentTurn, map[string]any{"phase": "completed"})
	q := Query{ToolOrigin: 1, Revision: 2}
	first := j.answer(t, q).(*v.FeedToolDetail)
	if first.Next == "" || *first.Input != input[:len(input)-4] || first.Output != nil {
		t.Fatal("input continuation")
	}
	q.Cursor = first.Next
	result := j.tool("A", "completed")
	result.TurnID = "later"
	result.Data["input"], result.Data["input_recovered"] = "short", true
	result.Data["output"], result.Data["truncated_for_storage"] = output, true
	j.fails(t, q, ErrStale)
	q.Revision = 3
	j.fails(t, q, ErrCursor)
	q.Cursor = ""
	var in, out string
	for count := 1; ; count++ {
		piece := j.answer(t, q).(*v.FeedToolDetail)
		size := 0
		for _, s := range []*string{piece.Input, piece.Output} {
			if s != nil {
				if !utf8.ValidString(*s) {
					t.Fatal("split UTF-8")
				}
				size += len(*s)
			}
		}
		if piece.Input != nil {
			in += *piece.Input
		}
		if piece.Output != nil {
			out += *piece.Output
		}
		raw, _ := json.Marshal(piece)
		if size > v.FeedToolChunkBytes || strings.Contains(string(raw), "DO_NOT_EXPORT") || piece.InputRecovered || piece.OutputShortenedInStorage == nil || !*piece.OutputShortenedInStorage {
			t.Fatal("detail limits or provenance")
		}
		if piece.Next == "" {
			break
		}
		if count >= 3 || piece.Next == q.Cursor {
			t.Fatal("no progress")
		}
		q.Cursor = piece.Next
		if _, err := (Reader{Store: &j}).read(t.Context(), "other", "conv", q); !errors.Is(err, c.ErrNotFound) {
			t.Fatal(err)
		}
	}
	if input != in || output != out {
		t.Fatal("reassembly")
	}
	page := j.answer(t, Query{}).(v.FeedPage)
	if len(page.Items) != 2 || page.Items[0].Incomplete.ReasonCode != v.IncompleteCrossTurn || !page.Items[0].Data.(v.FeedToolData).OutputTruncated {
		t.Fatal("pairing or preview")
	}
	j.floor = 1
	j.fails(t, q, c.ErrNotFound)
}

func TestFeedStoredOutput(t *testing.T) {
	var j journal
	for _, full := range []bool{true, false} {
		e := j.tool("orphan", "completed")
		e.Full = full
		e.Data["output"] = ""
		d := j.answer(t, Query{ToolOrigin: e.Seq, Revision: e.Seq}).(*v.FeedToolDetail)
		if d.Output == nil || *d.Output != "" || d.Input != nil || (d.OutputShortenedInStorage != nil) != full || full && *d.OutputShortenedInStorage {
			t.Fatal(d)
		}
	}
}

func TestFeedCardTool(t *testing.T) {
	var j journal
	j.tool("q", "started").Data["name"] = "mcp__pandbox__ask_user"
	tail := j.answer(t, Query{}).(v.FeedPage)
	if len(tail.Items) != 0 {
		t.Fatal(tail)
	}
	for i, result := range []string{"Question #6 is open.", "refused"} {
		if i > 0 {
			j.tool("q", "started").Data["name"] = "ask_user"
		}
		e := j.tool("q", "completed")
		e.Data["name"], e.Data["output"] = "ask_user", result
	}
	got := j.answer(t, Query{Changes: true, After: tail.Changes}).(v.FeedChanges)
	if len(got.Items) != 1 || got.Items[0].ID != "t:3" {
		t.Fatal(got)
	}
}

func TestFeedLiveAndReused(t *testing.T) {
	var j journal
	j.tool("x", "started")
	tail := j.answer(t, Query{}).(v.FeedPage)
	q := Query{Changes: true, After: tail.Changes, Open: []string{"t:1", "t:1", "e:99"}}
	live := Reader{Store: &j, Live: func(context.Context, string, string) *c.Conversation {
		a := c.Participant{Role: c.Primary, Generation: 1, ExecutionID: "private-exec", Stream: &c.StreamHealth{State: c.StreamAttached}, ActiveTools: []c.ActiveTool{{ID: "x", TurnID: "turn"}}}
		return &c.Conversation{EventSeq: 1, Participants: []c.Participant{a}}
	}}
	got, err := live.read(t.Context(), "owner", "conv", q)
	if err != nil {
		t.Fatal(err)
	}
	checks := got.(v.FeedChanges).Liveness
	if len(checks) != 1 || checks[0].Liveness.State != v.FeedLiveRunning {
		t.Fatal(checks)
	}
	j.tool("x", "started")
	d := j.answer(t, q).(v.FeedChanges)
	if len(d.Items) != 2 || d.Items[0].Incomplete.ReasonCode != v.IncompleteToolIDReused || d.Items[0].Rev != 2 || d.Items[1].State != "open" || len(d.Liveness) != 0 {
		t.Fatal(d)
	}
}

func TestFeedOutputGapOverridesListedCodexTool(t *testing.T) {
	var j journal
	j.tool("x", "started").Agent = "codex"
	j.add(c.EventAgentOutputGap, nil).Role = c.Peer
	reads := 0
	reader := Reader{Store: &j, Live: func(context.Context, string, string) *c.Conversation {
		reads++
		a := c.Participant{Role: c.Primary, Generation: 1, ExecutionID: "private-exec", Stream: &c.StreamHealth{State: c.StreamAttached}, ActiveTools: []c.ActiveTool{{ID: "x", TurnID: "turn"}}}
		return &c.Conversation{EventSeq: uint64(len(j.events)), Participants: []c.Participant{a}}
	}}
	read := func(q Query) any {
		t.Helper()
		got, err := reader.read(t.Context(), "owner", "conv", q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := read(Query{}).(v.FeedPage)
	if before.Items[0].Liveness.State != v.FeedLiveRunning || reads != 1 {
		t.Fatal("peer gap affected primary tool")
	}
	gap := j.add(c.EventAgentOutputGap, nil)
	want := v.FeedLiveness{State: v.FeedLiveUnknown, CheckedThrough: gap.Seq, ReasonCode: v.IncompleteOutputGap}
	page := read(Query{}).(v.FeedPage)
	changes := read(Query{After: before.Changes, Changes: true}).(v.FeedChanges)
	for _, items := range [][]v.FeedItem{page.Items, changes.Items} {
		if len(items) == 0 || items[0].ID != "t:1" || items[0].Rev != gap.Seq || items[0].Liveness == nil || *items[0].Liveness != want {
			t.Fatalf("gap update: %+v", items)
		}
	}
	checks := read(Query{After: page.Changes, Changes: true, Open: []string{"t:1"}}).(v.FeedChanges).Liveness
	if len(checks) != 1 || checks[0].Liveness != want || reads != 1 {
		t.Fatalf("open checks %+v, runner reads %d", checks, reads)
	}
}

func TestFeedClosingManyStarts(t *testing.T) {
	var j journal
	j.add(c.EventAgentTurn, map[string]any{"phase": "started"})
	for n := range 105 {
		j.tool(fmt.Sprint(n), "started")
	}
	j.tool("background", "started").Agent = "codex"
	for range maxEvents + 5 {
		j.add("hidden", nil)
	}
	tail := j.answer(t, Query{}).(v.FeedPage)
	end := j.add(c.EventAgentTurn, map[string]any{"phase": "completed"})
	seen := map[string]bool{}
	next := tail.Changes
	for n := 0; ; n++ {
		d := j.answer(t, Query{Changes: true, After: next}).(v.FeedChanges)
		if next == d.Next || n > 5 {
			t.Fatal("stalled", n)
		}
		next = d.Next
		for _, i := range d.Items {
			if seen[i.ID] || i.Rev != end.Seq || i.Kind == v.FeedTool && i.State != "ended" {
				t.Fatal(i)
			}
			seen[i.ID] = true
		}
		if !d.More {
			break
		}
	}
	if len(seen) != 106 || seen["t:107"] {
		t.Fatal(len(seen))
	}
	j.add(c.EventAgentStatus, map[string]any{"state": "idle"})
	d := j.answer(t, Query{Changes: true, After: next}).(v.FeedChanges)
	for d.More {
		d = j.answer(t, Query{Changes: true, After: d.Next}).(v.FeedChanges)
	}
	if len(d.Items) != 1 || d.Items[0].ID != "t:107" {
		t.Fatal(d)
	}
}

type countedJournal struct {
	*journal
	windows   []int
	backwards int
}

func (j *countedJournal) FeedWindow(ctx context.Context, b *Budget, id string, lo, hi uint64, n int, desc bool) ([]Event, error) {
	j.windows = append(j.windows, n)
	return j.journal.FeedWindow(ctx, b, id, lo, hi, n, desc)
}

func (j *countedJournal) FeedToolWindow(ctx context.Context, b *Budget, id string, lo, hi uint64, n int) ([]Event, error) {
	j.backwards++
	return j.journal.FeedToolWindow(ctx, b, id, lo, hi, n)
}

func TestFeedClosingStopsAtEarlierBoundaries(t *testing.T) {
	for _, tc := range []string{"gap", "idle", "solo", "pair", "resumed pair"} {
		t.Run(tc, func(t *testing.T) {
			j := &countedJournal{journal: &journal{}}
			for range 10000 {
				j.add("hidden", nil)
			}
			stop := func(role c.Role) { j.add(c.EventAgentStatus, map[string]any{"state": "idle"}).Role = role }
			if tc == "gap" {
				j.add(c.EventAgentOutputGap, nil)
			} else {
				stop(c.Primary)
			}
			start := j.tool("current", "started").Seq
			if tc == "pair" || tc == "resumed pair" {
				if tc == "resumed pair" {
					for range maxEvents + 5 {
						j.add("hidden", nil)
					}
				}
				stop(c.Peer)
			}
			if tc == "gap" {
				j.add(c.EventAgentOutputGap, nil).Role = c.Peer
			}
			if tc == "idle" {
				j.add(c.EventAgentOutputGap, nil)
			}
			pos := position{seq: uint64(len(j.events))}
			switch tc {
			case "gap":
				j.add(c.EventAgentOutputGap, nil)
			case "idle":
				stop(c.Primary)
			default:
				j.add(c.EventConversationStatus, map[string]any{"status": "stopped"}).Role = ""
			}
			read := func() v.FeedChanges {
				r := j.read(t)
				r.store = j
				result, err := r.changes(pos, nil)
				if err != nil {
					t.Fatal(err)
				}
				d := result.(v.FeedChanges)
				pos, _, err = decode("conv", "changes", d.Next)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			d := read()
			wantWindows := 1
			if tc == "resumed pair" {
				if !d.More || pos.offset == 0 {
					t.Fatal(d)
				}
				d = read()
				if len(j.windows) != 2 || j.windows[1] != 1 {
					t.Fatal(j.windows)
				}
				wantWindows = 6
			}
			if d.More || j.backwards != wantWindows {
				t.Fatal(d.More, j.backwards)
			}
			var found int
			for _, item := range d.Items {
				if item.OriginSeq == start && item.Rev == uint64(len(j.events)) {
					found++
				}
			}
			if found != 1 {
				t.Fatal(d)
			}
		})
	}
}

func TestFeedLiveTimeoutIsNotCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var j journal
		j.tool("x", "started")
		j.tool("y", "started")
		calls := 0
		reader := Reader{Store: &j, Live: func(ctx context.Context, _, _ string) *c.Conversation {
			calls++
			if calls == 1 {
				<-ctx.Done()
				return nil
			}
			return &c.Conversation{EventSeq: 2, Participants: []c.Participant{{Role: c.Primary, Generation: 1, ExecutionID: "private-exec", Stream: &c.StreamHealth{State: c.StreamAttached}, ActiveTools: []c.ActiveTool{{ID: "x", TurnID: "turn"}}}}}
		}}
		got, err := reader.read(t.Context(), "owner", "conv", Query{})
		if err != nil {
			t.Fatal(err)
		}
		items := got.(v.FeedPage).Items
		if calls != 2 || len(items) != 2 || items[0].Liveness.State != v.FeedLiveRunning || items[1].Liveness.State != v.FeedLiveUnknown || items[1].Liveness.ReasonCode != "" {
			t.Fatalf("calls %d, items %+v", calls, items)
		}
	})
}

func TestFeedLiveUsesParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var j journal
		e := j.tool("x", "started")
		r := j.read(t)
		r.live = &liveBudget{parent: r.ctx}
		r.softDeadline = time.Now().Add(time.Millisecond)
		r.live.lookup = func(ctx context.Context, _, _ string) *c.Conversation {
			time.Sleep(2 * time.Millisecond)
			if ctx.Err() != nil {
				t.Fatal("scan deadline reached live lookup")
			}
			return nil
		}
		if err := r.scan(func() error {
			if got := r.liveness(*e, false); got.ReasonCode != v.FeedLiveRunnerAbsent {
				t.Fatal(got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFeedLiveScopeMismatch(t *testing.T) {
	var j journal
	e := j.tool("x", "started")
	for _, tc := range []struct {
		name              string
		seq               uint64
		generation        int
		execution, reason string
	}{
		{"ahead", 2, 1, "private-exec", v.FeedLiveStateAhead},
		{"behind", 0, 1, "private-exec", ""},
		{"generation", 1, 2, "private-exec", ""},
		{"execution", 1, 1, "other", ""},
		{"legacy", 1, 1, "private-exec", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := j.read(t)
			r.state = &c.Conversation{EventSeq: tc.seq, Participants: []c.Participant{{Role: c.Primary, Generation: tc.generation, ExecutionID: tc.execution, Stream: &c.StreamHealth{State: c.StreamAttached}}}}
			event := *e
			if tc.name == "legacy" {
				event.Generation = 0
			}
			got := r.liveness(event, false)
			if got.State != v.FeedLiveUnknown || got.ReasonCode != tc.reason {
				t.Fatal(got)
			}
			raw, err := json.Marshal(got)
			if err != nil || (tc.reason == "" && strings.Contains(string(raw), "reason_code")) {
				t.Fatal(string(raw), err)
			}
		})
	}
}

func TestFeedLiveWaitBudget(t *testing.T) {
	const tools = 50
	for _, tc := range []struct {
		name         string
		changes      bool
		held         int
		advanceFloor bool
	}{
		{"page", false, 0, false},
		{"page after retention", false, 0, true},
		{"changes", true, 0, false},
		{"changes and open", true, tools - 1, false},
		{"open only", true, tools, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var j journal
				floor := j.add("hidden", nil).Seq // retention can advance without removing a tool
				if !tc.advanceFloor {
					j.floor = floor
				}
				var q Query
				for n := range tools {
					e := j.tool(fmt.Sprint(n), "started")
					if n < tc.held {
						q.Open = append(q.Open, fmt.Sprintf("t:%d", e.Seq))
					}
				}
				if tc.changes {
					q.Changes = true
					q.After = position{seq: floor + uint64(tc.held)}.encode("conv", "changes")
				}
				calls := 0
				reader := Reader{Store: &j, Live: func(ctx context.Context, _, _ string) *c.Conversation {
					calls++
					if tc.advanceFloor {
						j.floor = floor
					}
					<-ctx.Done()
					return nil
				}}
				start := time.Now()
				result, err := reader.read(t.Context(), "owner", "conv", q)
				if err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); calls != 2 || elapsed > 200*time.Millisecond {
					t.Errorf("%d live calls in %v", calls, elapsed)
				}
				want := v.FeedLiveness{State: v.FeedLiveUnknown, CheckedThrough: floor + tools}
				var items []v.FeedItem
				switch got := result.(type) {
				case v.FeedPage:
					if tc.changes || got.Floor != j.floor || got.Before != "" {
						t.Fatalf("incomplete page, floor %d, before %q", got.Floor, got.Before)
					}
					items = got.Items
				case v.FeedChanges:
					if !tc.changes || got.More || len(got.Liveness) != tc.held || got.Next != (position{seq: want.CheckedThrough}).encode("conv", "changes") {
						t.Fatalf("incomplete changes, more %t, checks %d", got.More, len(got.Liveness))
					}
					for _, u := range got.Liveness {
						if u.Liveness != want {
							t.Fatal(u)
						}
					}
					items = got.Items
				default:
					t.Fatalf("unexpected %T", result)
				}
				if len(items) != tools-tc.held {
					t.Fatalf("got %d items", len(items))
				}
				for _, item := range items {
					if item.State != v.FeedToolOpen || item.Liveness == nil || *item.Liveness != want {
						t.Fatalf("%s: %+v", item.ID, item.Liveness)
					}
				}
			})
		})
	}
}
