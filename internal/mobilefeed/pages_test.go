package mobilefeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

func TestFeedQuestionExamples(t *testing.T) {
	j := journal{floor: 4500, events: make([]Event, 4500)}
	base := time.Date(2026, 12, 2, 12, 20, 0, 0, time.UTC)
	for n := 1; n <= 40; n++ {
		e := j.add("hidden", nil)
		e.At = base.Add(time.Second * time.Duration(n))
		switch n {
		case 2, 21:
			e.Type, e.TurnID = c.EventUserQuestion, "turn-19"
			e.Data = map[string]any{"question_id": 6, "question": "Keep the CSV export?", "phase": "asked"}
			if n == 21 {
				e.Data["phase"], e.Data["answer"], e.Data["choice"], e.Data["choice_label"] = "answered", "Keep CSV.", 1, "yes"
			}
		case 10, 15, 34:
			e.Type, e.TurnID, e.Role, e.Agent, e.Generation = c.EventUserQuestion, "turn-6", c.Peer, "codex", 2
			e.Data = map[string]any{"question_id": 7, "question": "!4 Add the export button", "phase": map[int]string{10: "checks", 15: "open", 34: "merged"}[n], "merge_url": "https://example.invalid/4"}
		case 22, 35:
			e.Type = c.EventUserInput
			e.Data = map[string]any{"message_id": fmt.Sprint("msg-", e.Seq), "to": "primary", "delivery": "steer", "question_id": 6, "from_web": true, "text": "Answer from the Questions page:\n#6 Keep the CSV export? → yes. Keep CSV."}
			if n == 35 {
				e.Data["text"], e.Data["question_id"], e.Data["from_web"] = "Update from Pandbox, not from the user:\n#7 MR !4 → merged into main on GitLab.\nThe result of the pipeline of main arrives later. Do not poll.", 7, false
			}
		}
	}
	check := func(name string, items []v.FeedItem) {
		t.Helper()
		data, err := os.ReadFile("../mobileview/testdata/feed_questions" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var doc struct{ Items any }
		if err = json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		buf, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err = json.Unmarshal(buf, &got); err != nil || !reflect.DeepEqual(got, doc.Items) {
			t.Fatalf("%s: %s", name, buf)
		}
	}
	initial := j
	initial.events = j.events[:4515]
	tail := initial.answer(t, Query{}).(v.FeedPage)
	check("", tail.Items)
	check("_changes", j.answer(t, Query{After: tail.Changes, Changes: true}).(v.FeedChanges).Items)
	check("_before", j.answer(t, Query{Before: position{seq: 4520}.encode("conv", "before")}).(v.FeedPage).Items)
	check("_changes", j.answer(t, Query{AroundQuestion: 6}).(v.FeedPage).Items)
	j.fails(t, Query{AroundQuestion: 8}, c.ErrNotFound)
}

type feedRows map[string]v.FeedItem

func (rows feedRows) apply(t *testing.T, items []v.FeedItem) {
	t.Helper()
	for _, i := range items {
		if old, ok := rows[i.ID]; ok && old.Rev == i.Rev {
			old.Liveness = i.Liveness
			if !reflect.DeepEqual(old, i) {
				t.Fatalf("same revision differed: %s/%d", i.ID, i.Rev)
			}
		}
		if rows[i.ID].Rev <= i.Rev {
			rows[i.ID] = i
		}
	}
}

func (j *journal) backwards(t *testing.T) feedRows {
	rows := feedRows{}
	page := j.answer(t, Query{}).(v.FeedPage)
	for {
		rows.apply(t, page.Items)
		if page.Before == "" {
			if page.Range.FromSeq != j.floor+1 {
				t.Fatal("missing prefix")
			}
			return rows
		}
		before := j.answer(t, Query{Before: page.Before}).(v.FeedPage)
		if before.Range.ThroughSeq+1 != page.Range.FromSeq || page.Range.FromSeq <= before.Range.FromSeq {
			t.Fatal("before gap")
		}
		page = before
	}
}

func (j *journal) comparePaths(t *testing.T, from int) {
	initial := *j
	initial.events = j.events[:from]
	live := initial.backwards(t)
	cursor := initial.answer(t, Query{}).(v.FeedPage).Changes
	for n := 0; ; n++ {
		change := j.answer(t, Query{After: cursor, Changes: true}).(v.FeedChanges)
		live.apply(t, change.Items)
		if !change.More {
			break
		}
		if n > 50 || cursor == change.Next {
			t.Fatal("no progress")
		}
		cursor = change.Next
	}
	tail := j.answer(t, Query{}).(v.FeedPage)
	jump := j.answer(t, Query{AroundQuestion: 6}).(v.FeedPage)
	if jump.Range.FromSeq != j.floor+1 || jump.Range.ThroughSeq+1 >= tail.Range.FromSeq {
		t.Fatal("expected an unloaded interval")
	}
	around := feedRows{}
	around.apply(t, tail.Items)
	around.apply(t, jump.Items)
	for jump.Range.ThroughSeq+1 < tail.Range.FromSeq {
		if jump.After == "" {
			t.Fatal("no after")
		}
		page := j.answer(t, Query{After: jump.After}).(v.FeedPage)
		if page.Range.FromSeq != jump.Range.ThroughSeq+1 || page.Range.ThroughSeq <= jump.Range.ThroughSeq {
			t.Fatal("after gap")
		}
		around.apply(t, page.Items)
		jump = page
	}
	before := j.backwards(t)
	for route, items := range map[string]feedRows{"live": live, "around": around} {
		if !reflect.DeepEqual(items, before) {
			for id, i := range before {
				if !reflect.DeepEqual(items[id], i) {
					t.Fatalf("%s %s: got %+v want %+v", route, id, items[id], i)
				}
			}
			t.Fatalf("%s extra rows %d vs %d", route, len(items), len(before))
		}
	}
}

func TestFeedPathsAfterRetention(t *testing.T) {
	for seed := range 5 {
		r := rand.New(rand.NewPCG(43, uint64(seed)))
		var j journal
		for range 60 {
			j.add(c.EventAgentText, map[string]any{"text": "removed"})
		}
		j.add(c.EventUserQuestion, map[string]any{"question_id": 6, "phase": "asked", "question": "Proceed?"})
		j.add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": "open", "merge_url": "https://example.invalid/1"})
		start := len(j.events)
		for n := range 320 {
			id := fmt.Sprint(r.IntN(16))
			switch r.IntN(9) {
			case 0:
				j.tool(id, "started")
			case 1:
				j.tool(id, "completed")
			case 2:
				j.add("hidden", nil)
			case 3:
				j.add(c.EventAgentOutputGap, nil)
			case 4:
				j.add(c.EventAgentStatus, map[string]any{"state": "idle"})
			default:
				j.add(c.EventAgentText, map[string]any{"text": fmt.Sprint("line ", n)})
			}
		}
		for idx, phase := range []string{"answered", "merged"} {
			n := idx + 6
			j.add(c.EventUserQuestion, map[string]any{"question_id": n, "phase": phase})
			j.add(c.EventUserInput, map[string]any{"question_id": n, "message_id": fmt.Sprint("msg", n), "text": "reply"})
		}
		tail := j.answer(t, Query{}).(v.FeedPage)
		j.floor = uint64(45 + r.IntN(16))
		clear(j.events[:j.floor])
		j.comparePaths(t, start)
		j.floor = uint64(len(j.events) - 2)
		if reset := j.answer(t, Query{Before: tail.Before}).(v.FeedReset); reset.Reset.ReasonCode != v.FeedResetBelowFloor {
			t.Fatal(reset)
		}
		j.fails(t, Query{AroundQuestion: 6}, c.ErrNotFound)
	}
}

func TestFeedPageTargets(t *testing.T) {
	var j journal
	for n := range 2000 {
		j.add(c.EventAgentText, map[string]any{"text": strings.Repeat("a", 1024*(1+n%8))})
	}
	started := time.Now()
	tail := j.answer(t, Query{}).(v.FeedPage)
	elapsed := time.Since(started)
	data, _ := json.Marshal(tail)
	t.Logf("in-memory 2000 events, %d rows, %d bytes, Read %s", len(tail.Items), len(data), elapsed)
	if len(tail.Items) != pageRows || len(data) > pageBytes+1024 {
		t.Fatal(len(data))
	}
	for range 8 {
		j.add(c.EventAgentText, map[string]any{"text": strings.Repeat("b", 70000)})
	}
	if got := j.answer(t, Query{}).(v.FeedPage); len(got.Items) != 3 {
		t.Fatal(len(got.Items))
	}
	j.add(c.EventAgentText, map[string]any{"text": strings.Repeat("c", pageBytes+1)})
	if got := j.answer(t, Query{}).(v.FeedPage); len(got.Items) != 1 || got.Before == "" {
		t.Fatal("large row missing")
	}
}

func TestFeedCursorBounds(t *testing.T) {
	var j journal
	p := j.answer(t, Query{}).(v.FeedPage)
	j.fails(t, Query{Before: p.Changes}, ErrCursor)
	j.fails(t, Query{Changes: true, After: position{}.encode("other", "changes")}, ErrCursor)
	j.fails(t, Query{Changes: true, After: p.Changes, Open: make([]string, 65)}, c.ErrInvalidInput)
	j.add(c.EventAgentText, map[string]any{"text": "hello"})
	j.floor = 1
	if reset := j.answer(t, Query{Changes: true, After: p.Changes}).(v.FeedReset); reset.Reset.ReasonCode != v.FeedResetBelowFloor {
		t.Fatal(reset)
	}
	j.unavailable = true
	j.fails(t, Query{}, c.ErrUnavailable)
}

// Expire the soft limit during the first message without sleeping.
type slowMessages struct {
	*journal
	expire  func()
	origins int
	block   string
}

func (j *slowMessages) FeedMessageEvent(ctx context.Context, b *Budget, conv, id string, types []string, lo, hi uint64, last bool) (*Event, error) {
	if !last {
		j.origins++
		if id == j.block {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if j.expire != nil {
			j.expire()
		}
	}
	return j.journal.FeedMessageEvent(ctx, b, conv, id, types, lo, hi, last)
}

func TestFeedSoftDeadlineAndMessageCache(t *testing.T) {
	j := &slowMessages{journal: &journal{}}
	j.add(c.EventUserInput, map[string]any{"message_id": "a", "text": "first"})
	j.add(c.EventMessageSending, map[string]any{"message_id": "a"})
	j.add(c.EventMessageDelivered, map[string]any{"message_id": "a"})
	j.add(c.EventUserInput, map[string]any{"message_id": "b", "text": "second"})
	for _, kind := range []string{"tail", "changes"} {
		r := j.read(t)
		r.store = j
		j.expire = func() { r.softDeadline = time.Now().Add(-time.Second) }
		if kind == "tail" {
			got, err := r.answer(Query{})
			if err != nil {
				t.Fatal(err)
			}
			p := got.(v.FeedPage)
			if len(p.Items) != 1 || p.Items[0].ID != "m:b" || p.Before == "" || p.Range.FromSeq != 4 {
				t.Fatal(p)
			}
			older := j.answer(t, Query{Before: p.Before}).(v.FeedPage)
			if len(older.Items) != 1 || older.Items[0].ID != "m:a" {
				t.Fatal(older)
			}
		} else {
			got, err := r.changes(position{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			part := got.(v.FeedChanges)
			pos, _, err := decode("conv", "changes", part.Next)
			if err != nil || !part.More || pos.seq != 1 || len(part.Items) != 1 || part.Items[0].Rev != 3 {
				t.Fatal(part, err)
			}
			next := j.answer(t, Query{Changes: true, After: part.Next}).(v.FeedChanges)
			if next.More || len(next.Items) != 2 || next.Items[1].ID != "m:b" {
				t.Fatal(next)
			}
		}
	}
	j.expire = nil
	j.origins = 0
	r := j.read(t)
	r.store = j
	if _, err := r.changes(position{}, nil); err != nil || j.origins != 2 {
		t.Fatal(err, j.origins)
	}
}

func TestFeedSoftDeadlineDuringSeek(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := &slowMessages{journal: &journal{}, block: "blocked"}
		reader := Reader{Store: j}
		j.add(c.EventUserInput, map[string]any{"message_id": "blocked"})
		if _, err := reader.read(t.Context(), "owner", "conv", Query{}); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrBudget) {
			t.Fatalf("first seek timeout: %v", err)
		}
		j.events = nil
		for _, id := range []string{"first", "blocked", "last"} {
			j.add(c.EventUserInput, map[string]any{"message_id": id, "text": id})
		}
		for _, query := range []Query{{}, {Changes: true, After: position{}.encode("conv", "changes")}} {
			start := time.Now()
			got, err := reader.read(t.Context(), "owner", "conv", query)
			if err != nil || time.Since(start) != softReadLimit {
				t.Fatal(err, time.Since(start))
			}
			switch part := got.(type) {
			case v.FeedPage:
				if part.Range.FromSeq != 3 || len(part.Items) != 1 || part.Before == "" {
					t.Fatal(part)
				}
			case v.FeedChanges:
				pos, _, err := decode("conv", "changes", part.Next)
				if err != nil || pos.seq != 1 || !part.More || len(part.Items) != 1 {
					t.Fatal(err, part)
				}
			default:
				t.Fatalf("%T", got)
			}
		}
	})
}

func TestFeedEncodedAnswerLimit(t *testing.T) {
	// Two JSON quotes and the trailing newline count against the same cap.
	value := strings.Repeat("a", v.FeedAnswerBytes-3)
	body, err := encodeAnswer(value)
	if err != nil || len(body) != v.FeedAnswerBytes || body[len(body)-1] != '\n' {
		t.Fatalf("length %d: %v", len(body), err)
	}
	if body, err = encodeAnswer(value + "b"); !errors.Is(err, ErrBudget) || body != nil {
		t.Fatalf("oversized response: %d, %v", len(body), err)
	}
}
