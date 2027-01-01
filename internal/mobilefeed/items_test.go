package mobilefeed

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// journal is a deliberately simple in-memory reference for the indexed seeks.
type journal struct {
	events      []Event
	floor       uint64
	unavailable bool
}

func (j *journal) add(kind string, data map[string]any) *Event {
	seq := uint64(len(j.events) + 1)
	j.events = append(j.events, Event{Event: c.Event{ConversationID: "conv", Type: kind, At: time.Unix(int64(seq), 0).UTC(), Seq: seq, Data: data, Full: true, Role: c.Primary, Agent: "claude", Generation: 1, ExecutionID: "private-exec", TurnID: "turn"}})
	return &j.events[seq-1]
}

func (j *journal) FeedReady() bool { return !j.unavailable }
func (j *journal) HistorySession(_ context.Context, owner, id string) (string, error) {
	if owner != "owner" || id != "conv" {
		return "", c.ErrNotFound
	}
	return "session", nil
}

func (j *journal) FeedBounds(context.Context, string) (uint64, uint64, error) {
	return j.floor, uint64(len(j.events)), nil
}

func (j *journal) FeedFloor(context.Context, string) (uint64, error) { return j.floor, nil }
func (j *journal) FeedWindow(_ context.Context, _ *Budget, _ string, above, through uint64, n int, desc bool) ([]Event, error) {
	if through <= above {
		return nil, nil
	}
	result := slices.Clone(j.events[above:through])
	if desc {
		slices.Reverse(result)
	}
	return result[:min(n, len(result))], nil
}

func (j *journal) FeedEventsAt(_ context.Context, _ *Budget, _ string, seqs []uint64) ([]Event, error) {
	var result []Event
	for _, seq := range seqs {
		if seq > j.floor && seq <= uint64(len(j.events)) {
			result = append(result, j.events[seq-1])
		}
	}
	return result, nil
}

func (j *journal) find(lo, hi uint64, last bool, match func(Event) bool) (*Event, error) {
	for i := lo; i < hi; i++ {
		idx := i
		if last {
			idx = hi - 1 - (i - lo)
		}
		if match(j.events[idx]) {
			return &j.events[idx], nil
		}
	}
	return nil, nil
}

func (j *journal) FeedQuestionEvent(_ context.Context, _ *Budget, _ string, number int64, lo, hi uint64, last bool) (*Event, error) {
	return j.find(lo, hi, last, func(e Event) bool {
		return e.Type == c.EventUserQuestion && numberField(e.Data, "question_id") == number
	})
}

func (j *journal) FeedMessageEvent(_ context.Context, _ *Budget, _, id string, types []string, lo, hi uint64, last bool) (*Event, error) {
	return j.find(lo, hi, last, func(e Event) bool { return str(e.Data, "message_id") == id && slices.Contains(types, e.Type) })
}

func (j *journal) FeedTurnEvent(_ context.Context, _ *Budget, _ string, turn TurnScope, kind, phase string, lo, hi uint64, last bool) (*Event, error) {
	return j.find(lo, hi, last, func(e Event) bool {
		return scope(e) == turn && e.Type == kind && (phase == "" || str(e.Data, "phase") == phase)
	})
}

func (j *journal) FeedToolNeighbour(_ context.Context, _ *Budget, _ string, s ToolSeries, seq, lo, hi uint64, before bool) (*Event, error) {
	if before {
		hi = min(hi, seq-1)
	} else {
		lo = max(lo, seq)
	}
	return j.find(lo, hi, before, func(e Event) bool {
		return e.Type == c.EventAgentTool && (e.Data["phase"] == "started" || e.Data["phase"] == "completed") &&
			e.Data["tool_id"] == s.ToolID && e.Role == s.Role && e.Generation == s.Generation && e.ExecutionID == s.ExecutionID
	})
}

func (j *journal) FeedClosingEvent(_ context.Context, _ *Budget, _ string, kind Closing, role c.Role, lo, hi uint64) (*Event, error) {
	return j.find(lo, hi, false, func(e Event) bool {
		switch kind {
		case ClosingConversationEnded:
			return e.ForConversations().Type == c.EventConversationStatus && (e.Data["status"] == "failed" || e.Data["status"] == "stopped")
		case ClosingProcessEnded:
			return e.Role == role && e.Type == c.EventAgentStatus && slices.Contains(ProcessEndedStates, str(e.Data, "state"))
		case ClosingNewProcess:
			return e.Role == role && e.Type == c.EventAgentProcess
		case ClosingOutputGap:
			return e.Role == role && e.Type == c.EventAgentOutputGap
		}
		return false
	})
}

func (j *journal) read(t *testing.T) *read {
	return &read{ctx: t.Context(), store: j, budget: NewBudget(32 << 20), id: "conv", floor: j.floor, through: uint64(len(j.events))}
}

func TestFeedMessage(t *testing.T) {
	var j journal
	j.add(c.EventUserInput, map[string]any{"message_id": "m", "to": "primary", "text": "hello"})
	const file = "1234567812344abc8def123456789abc-log.txt"
	const path = "/workspace/attachments/" + file
	j.add(c.EventMessageEdited, map[string]any{"message_id": "m", "revision": int32(2), "text": "changed" + c.AttachmentHeader + "- " + path + "\n",
		"attachments": bson.A{bson.D{{Key: "file", Value: file}, {Key: "path", Value: path}}}})
	j.add(c.EventMessageSending, map[string]any{"message_id": "m"})
	j.add(c.EventMessageRequeued, map[string]any{"message_id": "m"})
	first := j.read(t)
	sent := j.add(c.EventMessageSending, map[string]any{"message_id": "m"}).At
	j.add(c.EventMessageDelivered, map[string]any{"message_id": "m", "turn_id": "t"})
	for _, r := range []*read{first, j.read(t)} {
		got, err := r.message("m")
		if err != nil || got == nil {
			t.Fatal(err)
		}
		m := got.Data.(v.FeedMessageData)
		if got.Rev != r.through || got.OriginSeq != 1 || m.Text != "changed" || m.Revision != 2 || len(m.Attachments) != 1 || m.Attachments[0].File != file || m.Attachments[0].Name != "log.txt" {
			t.Fatalf("%+v", got)
		}
		if r == first && (m.SentAt != nil || m.State != "accepted") || r != first && (m.State != "delivered" || m.TurnID != "t" || m.SentAt == nil || !m.SentAt.Equal(sent)) {
			t.Fatalf("%+v", m)
		}
	}
	j.floor = 1
	if m, err := j.read(t).message("m"); m != nil || err != nil {
		t.Fatalf("removed origin: %v %v", m, err)
	}
}

func TestFeedComposedText(t *testing.T) {
	for _, tc := range []struct{ text, want string }{{"visible" + c.AttachmentHeader + "- /private/path\n", "visible"}, {"opaque /private/path", ""}} {
		var j journal
		j.add(c.EventUserInput, map[string]any{"message_id": "m", "text": tc.text, "attachments": []map[string]any{{"file": "a"}}})
		i, err := j.read(t).message("m")
		if err != nil || i == nil {
			t.Fatal(err)
		}
		m := i.Data.(v.FeedMessageData)
		if m.Text != tc.want || i.FallbackText == "" || m.Incomplete == nil || m.Incomplete.ReasonCode != "text_composed" {
			t.Fatal(i)
		}
	}
}

func TestFeedFileExportDimensions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height any
		want          bool
	}{
		{"image", int32(4), int64(3), true},
		{"old event", nil, nil, false},
		{"width only", 4, nil, false},
		{"height only", nil, 3, false},
		{"zero width", 0, 3, false},
		{"negative height", 4, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var j journal
			data := map[string]any{"name": "shot.png", "size": 123}
			if tc.width != nil {
				data["width"] = tc.width
			}
			if tc.height != nil {
				data["height"] = tc.height
			}
			j.add(c.EventAgentFileExport, data)
			items := j.answer(t, Query{}).(v.FeedPage).Items
			want := v.FeedFileExportData{Name: "shot.png", Size: 123}
			if tc.want {
				want.Width, want.Height = 4, 3
			}
			if len(items) != 1 || items[0].Kind != v.FeedFileExport || items[0].Data != want {
				t.Fatalf("file export = %+v, want %+v", items, want)
			}
			raw, err := json.Marshal(items[0].Data)
			if err != nil || strings.Contains(string(raw), `"width"`) != tc.want || strings.Contains(string(raw), `"height"`) != tc.want {
				t.Fatalf("file export JSON = %s, %v", raw, err)
			}
		})
	}
}

// A file is shown with the replies of the agent that sent it.
func TestFeedFileExportVisibility(t *testing.T) {
	for role, want := range map[c.Role]string{c.Primary: v.FeedShowPrimary, c.Peer: v.FeedShowPeer, "": v.FeedShowSystem} {
		var j journal
		j.add(c.EventAgentFileExport, map[string]any{"name": "report.pdf", "size": 123}).Role = role
		items := j.answer(t, Query{}).(v.FeedPage).Items
		if len(items) != 1 || !slices.Equal(items[0].Visibility.AllOf, []string{want}) || items[0].Role != string(role) {
			t.Errorf("file of %q = %+v, want visibility %s", role, items, want)
		}
	}
}

func TestFeedQuestionURL(t *testing.T) {
	const link = "https://example.invalid/team/project/pull/4"
	for _, tc := range []struct{ phase, first, last, want string }{
		{"open", link, "", link},
		{"merged", "https://example.invalid/old", link, link},
		{"merged", link, "", link},
		{"merged", link, "http://example.invalid/4", ""},
		{"open", "https://user:password@example.invalid/team/project/pull/4?key=value#note", "", link},
		{"open", "https:///missing-host", "", ""},
	} {
		var j journal
		j.add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": "open", "merge_url": tc.first})
		if tc.phase != "open" {
			j.add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": tc.phase, "merge_url": tc.last})
		}
		card, err := j.read(t).question(7)
		if err != nil || card == nil {
			t.Fatal(card, err)
		}
		data := card.Data.(v.FeedQuestionData)
		if data.CardKind != v.FeedCardMergeRequest || data.URL != tc.want || card.State != tc.phase {
			t.Errorf("%+v: got %+v", tc, card)
		}
	}
}

func TestFeedPlanAndCard(t *testing.T) {
	var j journal
	j.add(c.EventUserQuestion, map[string]any{"question_id": int32(6), "phase": "asked", "question": "Keep?"})
	start := *j.add(c.EventAgentTurn, map[string]any{"phase": "started"})
	j.add(c.EventAgentTodo, map[string]any{"items": []c.PlanItem{{Text: "Try", Status: "pending"}}})
	j.add(c.EventUserQuestion, map[string]any{"question_id": 6, "phase": "answered", "question": "Keep?", "choice": 1, "choice_label": "yes", "answer": "OK"})
	j.add(c.EventUserInput, map[string]any{"question_id": 6})
	j.add(c.EventAgentTodo, map[string]any{"items": []c.PlanItem{}})
	r := j.read(t)
	card, err := r.question(6)
	if err != nil || card == nil || card.ID != "q:6" || card.Rev != 4 || card.OriginSeq != 1 || card.State != "answered" || card.Data.(v.FeedQuestionData).ChoiceLabel != "yes" {
		t.Fatal(card, err)
	}
	p, err := r.plan(start)
	if err != nil || p == nil || p.ID != "p:2" || p.Rev != 6 || len(p.Data.(v.FeedPlanData).Items) != 0 {
		t.Fatal(p, err)
	}
	j.floor = 2
	p, err = j.read(t).plan(j.events[5])
	if err != nil || p == nil || p.ID != "e:3" || p.Rev != 6 || p.Incomplete == nil {
		t.Fatal(p, err)
	}
}

func TestFeedEscapedText(t *testing.T) {
	var j journal
	event := j.add(c.EventAgentText, map[string]any{"text": strings.Repeat("☕<", 380000), "secret": "private"})
	item := single(*event)
	raw, err := json.Marshal(item)
	d := item.Data.(v.FeedTextData)
	if err != nil || len(raw) > v.FeedItemBytes || !d.Truncated || !utf8.ValidString(d.Text) || strings.Contains(string(raw), "private") {
		t.Fatal(len(raw), err)
	}
}

func (j *journal) FeedRoles(context.Context, string) ([]c.Role, error) {
	if slices.ContainsFunc(j.events, func(e Event) bool { return e.Role == c.Peer }) {
		return []c.Role{c.Primary, c.Peer}, nil
	}
	return []c.Role{c.Primary}, nil
}

func (j *journal) FeedToolWindow(ctx context.Context, b *Budget, id string, lo, hi uint64, n int) ([]Event, error) {
	return j.FeedWindow(ctx, b, id, lo, hi, n, true)
}
func (j *journal) FeedOpenProofs(ctx context.Context, b *Budget, id string, seqs []uint64) ([]Event, error) {
	return j.FeedEventsAt(ctx, b, id, seqs)
}

func (j *journal) FeedHasNextTool(ctx context.Context, b *Budget, id string, s ToolSeries, seq, through uint64) (bool, error) {
	next, err := j.FeedToolNeighbour(ctx, b, id, s, seq, 0, through, false)
	return next != nil, err
}

func TestFeedLocalCommandResult(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		storageCut, wantCut bool
	}{
		{"none", "", false, false},
		{"complete", "Working tree clean.", false, false},
		{"storage", "Partial output", true, true},
		{"encoded", strings.Repeat("☕<", 380000), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var j journal
			j.add(c.EventAgentTurn, map[string]any{"phase": "completed", "status": "completed", "local_command_result": tc.text,
				"truncated_for_storage": tc.storageCut, "failure": "private failure", "local_command": "private command"})
			got := j.answer(t, Query{}).(v.FeedPage).Items[0]
			raw, err := json.Marshal(got)
			data := got.Data.(v.FeedTurnOutcomeData)
			if err != nil || len(raw) > v.FeedItemBytes || data.Truncated != tc.wantCut || strings.Contains(string(raw), "private") {
				t.Fatal(err, len(raw), data.Truncated)
			}
			if tc.text == "" {
				if data.LocalCommandResult != nil || strings.Contains(string(raw), "truncated") {
					t.Fatal(string(raw))
				}
				return
			}
			if data.LocalCommandResult == nil {
				t.Fatal("missing result")
			}
			text := *data.LocalCommandResult
			if text == "" || !utf8.ValidString(text) || !strings.HasPrefix(tc.text, text) || (text != tc.text) != (tc.name == "encoded") {
				t.Fatal(len(text))
			}
		})
	}
}

func TestFeedMergeDecisionFallback(t *testing.T) {
	var j journal
	j.add(c.EventUserQuestion, map[string]any{"question_id": 7, "phase": "returned", "merge_url": "https://example.invalid/4"})
	j.add(c.EventUserInput, map[string]any{"message_id": "reply", "question_id": 7, "from_web": true, "text": "Answer from the Questions page:\n#7 MR !4 → returned. Add tests."})
	for floor := range uint64(2) {
		j.floor = floor
		item, err := j.read(t).message("reply")
		if err != nil || item == nil || item.FallbackText != "Your response to card #7" {
			t.Fatal(item, err)
		}
	}
}
