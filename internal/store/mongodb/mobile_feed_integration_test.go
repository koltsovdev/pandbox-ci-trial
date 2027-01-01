//go:build integration

package mongodb

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	c "github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// Real device authentication, HTTP and an isolated journal. The synthetic
// producer publishes new agent events between reads of older pages.
func TestMobileFeedOverHTTP(t *testing.T) {
	m := newMobileIntegration(t)
	issued, err := m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[0]))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	conv := c.Conversation{ID: "mobile-feed", OwnerID: auth.OwnerID, SessionID: "session", Status: c.StatusActive,
		Revision: 1, IdempotencyKey: "feed", Fingerprint: strings.Repeat("a", 64), CreatedAt: now, UpdatedAt: now, ActivityAt: now,
		Participants: []c.Participant{{Role: c.Primary, Spec: c.AgentSpec{Kind: "claude", Model: "opus", Effort: "high"}, State: c.AgentReady, Generation: 1, ExecutionID: "agent"}}}
	if ok, err := m.store.InsertConversation(m.ctx, conv); err != nil || !ok {
		t.Fatalf("conversation %t: %v", ok, err)
	}
	handler, err := httpapi.NewHandler(httpapi.HandlerConfig{Auth: m.a, Readiness: httpapi.NewReadiness(), Dependencies: m.store, DependencyCheckTimeout: time.Second,
		LifecycleContext: m.ctx, PublicOrigin: "https://pandbox.example", CookieSecure: true, MobileFeed: mobilefeed.Reader{Store: m.store}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	get := func(path string, status int, result any) int {
		t.Helper()
		req, err := http.NewRequestWithContext(m.ctx, http.MethodGet, server.URL+"/v1/conversations/"+conv.ID+"/feed"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+issued.Token)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, v.FeedAnswerBytes+1))
		if err != nil || len(body) > v.FeedAnswerBytes || resp.StatusCode != status || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("feed HTTP %d, size %d, want %d: %v", resp.StatusCode, len(body), status, err)
		}
		if result != nil {
			if err := json.Unmarshal(body, result); err != nil {
				t.Fatal(err)
			}
		}
		return len(body)
	}
	get("", 503, nil)
	if err = m.store.BuildFeedIndexes(m.ctx); err != nil {
		t.Fatal(err)
	}
	j := feedJournal{t: t, id: conv.ID, store: m.store, at: now}
	scope := mobilefeed.TurnScope{Role: c.Primary, Generation: 1, ExecutionID: "agent", TurnID: "turn"}
	add := func(kind string, data map[string]any) uint64 { return j.add(participant(kind, scope, data)) }
	for range 35 {
		add(c.EventAgentText, map[string]any{"text": "history"})
	}
	var old v.FeedPage
	j.flush()
	get("", 200, &old)
	if err = m.store.removeEventPrefix(m.ctx, conv.ID, 30); err != nil {
		t.Fatal(err)
	}
	ask := add(c.EventUserQuestion, map[string]any{"question_id": 6, "phase": "asked", "question": "Keep CSV?"})
	add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": "open", "merge_url": "https://example.invalid/4", "question": "!4 Export"})
	start := add(c.EventAgentTool, map[string]any{"phase": "started", "name": "bash", "tool_id": "pending", "input": "echo hi"})
	j.flush()
	var first v.FeedPage
	get("", 200, &first)
	if first.Floor != 30 || len(first.Items) != 8 {
		t.Fatal("retained tail")
	}
	changes := func(cursor string) v.FeedChanges {
		var delta v.FeedChanges
		get("/changes?after="+url.QueryEscape(cursor)+fmt.Sprintf("&open=t:%d", start), 200, &delta)
		if delta.Next == "" || delta.More && cursor == delta.Next {
			t.Fatal("stalled changes")
		}
		return delta
	}
	if d := changes(first.Changes); len(d.Liveness) != 1 || len(d.Items) != 0 {
		t.Fatal("open tool missing")
	}
	// Interleaved, reused series and origins spanning several windows.
	rng := rand.New(rand.NewPCG(27, 6))
	for n := range 360 {
		id := fmt.Sprint(rng.IntN(14))
		switch rng.IntN(8) {
		case 0:
			add(c.EventAgentTool, map[string]any{"tool_id": id, "phase": "started", "name": "bash"})
		case 1:
			add(c.EventAgentTool, map[string]any{"tool_id": id, "phase": "completed", "output": "ok"})
		case 2:
			add(c.EventAgentStream, map[string]any{"state": "attached"})
		default:
			add(c.EventAgentText, map[string]any{"text": fmt.Sprint("line ", n)})
		}
	}
	end := add(c.EventAgentTurn, map[string]any{"phase": "completed", "status": "completed"})
	j.flush()
	var tail v.FeedPage
	get("", 200, &tail)
	if tail.Before == "" || tail.Range.FromSeq <= ask {
		t.Fatal("need an older page")
	}
	// The visible scrollback must still agree after the producer answers
	// both cards and finishes a call while the old pages are loading.
	var before v.FeedPage
	get("?before="+url.QueryEscape(tail.Before), 200, &before)
	if before.Range.ThroughSeq+1 != tail.Range.FromSeq {
		t.Fatal("missing history")
	}
	answer := add(c.EventUserQuestion, map[string]any{"question_id": 6, "phase": "answered", "question": "Keep CSV?", "answer": "yes"})
	add(c.EventUserInput, map[string]any{"message_id": "answer", "question_id": 6, "from_web": true, "to": "primary", "text": "yes"})
	add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": "merged", "merge_url": "https://example.invalid/4", "question": "!4 Export"})
	add(c.EventUserInput, map[string]any{"message_id": "report", "question_id": 7, "to": "primary", "text": "merged"})
	done := add(c.EventAgentTool, map[string]any{"tool_id": "pending", "phase": "completed", "output": strings.Repeat("x", v.FeedToolChunkBytes+1)})
	j.flush()
	get(fmt.Sprintf("/tools/%d?rev=%d", start, end), 409, nil)
	var detail v.FeedToolDetail
	get(fmt.Sprintf("/tools/%d?rev=%d", start, done), 200, &detail)
	if detail.Next == "" || detail.Input == nil || *detail.Input != "echo hi" {
		t.Fatal("first tool part")
	}
	var rest v.FeedToolDetail
	get(fmt.Sprintf("/tools/%d?rev=%d&cursor=%s", start, done, url.QueryEscape(detail.Next)), 200, &rest)
	if rest.Next != "" || rest.Output == nil || detail.Output == nil || len(*rest.Output)+len(*detail.Output) != v.FeedToolChunkBytes+1 {
		t.Fatal("second tool part")
	}

	type rows map[string]v.FeedItem
	apply := func(result rows, items []v.FeedItem) {
		for _, item := range items {
			if prev, ok := result[item.ID]; ok && prev.Rev == item.Rev && !reflect.DeepEqual(prev, item) {
				t.Fatalf("different row for %s/%d", item.ID, item.Rev)
			}
			if item.Rev >= result[item.ID].Rev {
				result[item.ID] = item
			}
		}
	}
	live, scroll, jump := rows{}, rows{}, rows{}
	apply(live, first.Items)
	for cursor := first.Changes; ; {
		d := changes(cursor)
		apply(live, d.Items)
		if !d.More {
			break
		}
		cursor = d.Next
	}
	var latest v.FeedPage
	get("", 200, &latest)
	apply(scroll, latest.Items)
	apply(jump, latest.Items)
	for page := latest; page.Before != ""; {
		var prev v.FeedPage
		get("?before="+url.QueryEscape(page.Before), 200, &prev)
		if prev.Range.ThroughSeq+1 != page.Range.FromSeq || prev.Range.FromSeq >= page.Range.FromSeq {
			t.Fatal("before gap")
		}
		apply(scroll, prev.Items)
		page = prev
	}
	var page v.FeedPage
	get("?around_question=6", 200, &page)
	if page.Range.FromSeq != 31 || page.Range.ThroughSeq >= latest.Range.FromSeq {
		t.Fatal("expected a jump interval")
	}
	apply(jump, page.Items)
	for page.Range.ThroughSeq+1 < latest.Range.FromSeq {
		if page.After == "" {
			t.Fatal("missing after cursor")
		}
		var next v.FeedPage
		get("?after="+url.QueryEscape(page.After), 200, &next)
		if next.Range.FromSeq != page.Range.ThroughSeq+1 || next.Range.ThroughSeq < next.Range.FromSeq {
			t.Fatal("after gap")
		}
		apply(jump, next.Items)
		page = next
	}
	if live["q:6"].OriginSeq != ask || live["q:6"].Rev != answer || live["q:7"].State != "merged" || live[fmt.Sprint("t:", start)].Rev != done ||
		!reflect.DeepEqual(live, scroll) || !reflect.DeepEqual(scroll, jump) {
		t.Fatalf("changes %d, before %d, around %d", len(live), len(scroll), len(jump))
	}
	// From a place in the middle both cursors lead through the same rows.
	around, middle := rows{}, (ask+latest.Through)/2
	var center v.FeedPage
	get(fmt.Sprint("?around_seq=", middle), 200, &center)
	if center.Range.FromSeq > middle || center.Range.ThroughSeq < middle || center.Changes != "" {
		t.Fatalf("around %d: %+v", middle, center.Range)
	}
	apply(around, center.Items)
	for next := center; next.After != ""; {
		var part v.FeedPage
		get("?after="+url.QueryEscape(next.After), 200, &part)
		if part.Range.FromSeq != next.Range.ThroughSeq+1 || part.Range.ThroughSeq < part.Range.FromSeq {
			t.Fatal("gap after the middle")
		}
		apply(around, part.Items)
		next = part
	}
	for next := center; next.Before != ""; {
		var part v.FeedPage
		get("?before="+url.QueryEscape(next.Before), 200, &part)
		if part.Range.ThroughSeq+1 != next.Range.FromSeq {
			t.Fatal("gap before the middle")
		}
		apply(around, part.Items)
		next = part
	}
	if !reflect.DeepEqual(around, scroll) {
		t.Fatalf("around %d: %d rows, want %d", middle, len(around), len(scroll))
	}
	get(fmt.Sprint("?around_seq=", latest.Through+1), 400, nil)
	if err = m.store.removeEventPrefix(m.ctx, conv.ID, done); err != nil {
		t.Fatal(err)
	}
	get("?around_question=6", 404, nil)
	var earliest v.FeedPage
	get(fmt.Sprint("?around_seq=", middle), 200, &earliest)
	if earliest.Range.FromSeq != done+1 || earliest.Before != "" {
		t.Fatalf("around a removed place: %+v", earliest.Range)
	}
	var reset v.FeedReset
	get("/changes?after="+url.QueryEscape(old.Changes), 200, &reset)
	if reset.Reset.ReasonCode != v.FeedResetBelowFloor {
		t.Fatal(reset)
	}
}
