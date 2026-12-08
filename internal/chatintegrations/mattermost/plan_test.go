package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestMattermostPlanReplacesClearsAndRestoresOneCardPerRole(t *testing.T) {
	sender, writes := newPlanTestSender(t)
	room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary}, {Role: conversation.Peer},
	}}
	primary := planTestEvent(1, conversation.Primary, "turn", []conversation.PlanItem{})
	sendPlanTestEvent(t, sender, room, turnPlanTestEvent(primary, "started"), delivery.Ignored)
	sendPlanTestEvent(t, sender, room, primary, delivery.Ignored)

	first := []conversation.PlanItem{
		{Text: "check", Status: conversation.PlanInProgress},
		{Text: "respond", Status: conversation.PlanPending},
	}
	primary.Data["items"] = first
	sendPlanTestEvent(t, sender, room, primary, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Primary · Codex", "- ◐ check\n- ☐ respond")
	sendPlanTestEvent(t, sender, room, primary, delivery.Ignored)
	invalid := primary
	invalid.Data = map[string]any{"items": []conversation.PlanItem{{Text: "invalid", Status: "unknown"}}}
	sendPlanTestEvent(t, sender, room, invalid, delivery.Ignored)

	peer := planTestEvent(2, conversation.Peer, "turn", first)
	sendPlanTestEvent(t, sender, room, peer, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Peer · Codex", "- ◐ check\n- ☐ respond")

	// The second snapshot removes the old second step rather than merging.
	primary.Data["items"] = []conversation.PlanItem{{Text: "check", Status: conversation.PlanCompleted}}
	sendPlanTestEvent(t, sender, room, primary, delivery.Delivered)
	const patch = "/api/v4/posts/post-1/patch"
	checkPlanWrite(t, writes, http.MethodPut, patch, "Primary · Codex", "- ☑ check")
	primary.Data["items"] = []conversation.PlanItem{}
	sendPlanTestEvent(t, sender, room, primary, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPut, patch, "Primary · Codex", "Plan cleared")
	sendPlanTestEvent(t, sender, room, primary, delivery.Ignored)
	primary.Data["items"] = first
	sendPlanTestEvent(t, sender, room, primary, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPut, patch, "Primary · Codex", "- ◐ check\n- ☐ respond")

	sendPlanTestEvent(t, sender, room, turnPlanTestEvent(primary, "completed"), delivery.Delivered)
	done := inboundReceive(t, writes)
	if done.method != http.MethodPost || decodeBudgetTestCard(t, done.post).Title != "Done" {
		t.Fatalf("turn announcement changed: %+v", done)
	}
	sendPlanTestEvent(t, sender, room, primary, delivery.Ignored)
	newTurn := planTestEvent(3, conversation.Primary, "next-turn", first)
	sendPlanTestEvent(t, sender, room, turnPlanTestEvent(newTurn, "started"), delivery.Ignored)
	sendPlanTestEvent(t, sender, room, primary, delivery.Ignored)
	sendPlanTestEvent(t, sender, room, newTurn, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Primary · Codex", "- ◐ check\n- ☐ respond")

	// The peer can still update its own card after the primary changed turns.
	peer.Data["items"] = []conversation.PlanItem{{Text: "respond", Status: conversation.PlanCompleted}}
	sendPlanTestEvent(t, sender, room, peer, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPut, "/api/v4/posts/post-2/patch", "Peer · Codex", "- ☑ respond")
	stale := newTurn
	stale.Generation--
	sendPlanTestEvent(t, sender, room, stale, delivery.Ignored)
	claude := newTurn
	claude.Agent = "claude"
	sendPlanTestEvent(t, sender, room, claude, delivery.Ignored)
	if len(writes) != 0 {
		t.Fatalf("unexpected writes after close or duplicate: %d", len(writes))
	}
}

func TestMattermostPlanKeepsTheExistingToolThreadAnchor(t *testing.T) {
	sender, writes := newPlanTestSender(t)
	sender.generation, sender.routes = "link", &threadRoutes{}
	room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary}, {Role: conversation.Peer},
	}}
	plan := planTestEvent(2, conversation.Primary, "turn", []conversation.PlanItem{{Text: "check", Status: conversation.PlanInProgress}})
	text := plan
	text.Type, text.Data = conversation.EventAgentText, map[string]any{"text": "I'll check"}
	sendPlanTestEvent(t, sender, room, text, delivery.Delivered)
	if root := inboundReceive(t, writes); root.method != http.MethodPost || root.post.RootID != "" ||
		!strings.HasSuffix(root.post.Message, "I'll check") || sender.placement.Anchor(conversation.Primary) != "post-1" {
		t.Fatalf("text did not establish the existing anchor: %+v", root)
	}
	sendPlanTestEvent(t, sender, room, plan, delivery.Delivered)
	card := inboundReceive(t, writes)
	if card.method != http.MethodPost || card.post.RootID != "" || decodeBudgetTestCard(t, card.post).Title != "Plan" ||
		card.post.Props[threadRoleProp] != "primary" || card.post.Props[threadConversationProp] != room.ID ||
		card.post.Props[threadGenerationProp] != sender.generation || sender.routes.role("post-2") != conversation.Primary {
		t.Fatalf("Plan is not a routable root card: %+v", card)
	}
	plan.Data["items"] = []conversation.PlanItem{{Text: "check", Status: conversation.PlanCompleted}}
	sendPlanTestEvent(t, sender, room, plan, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPut, "/api/v4/posts/post-2/patch", "Primary · Codex", "- ☑ check")

	tool := plan
	tool.Type = conversation.EventAgentTool
	tool.Data = map[string]any{"phase": "started", "tool_id": "tool", "name": "Read"}
	sendPlanTestEvent(t, sender, room, tool, delivery.Delivered)
	if child := inboundReceive(t, writes); child.method != http.MethodPost || child.post.RootID != "post-1" {
		t.Fatalf("tool left the original anchor thread: %+v", child)
	}
	sendPlanTestEvent(t, sender, room, turnPlanTestEvent(plan, "completed"), delivery.Delivered)
	if end := inboundReceive(t, writes); end.method != http.MethodPost || end.post.RootID != "post-1" ||
		decodeBudgetTestCard(t, end.post).Title != "Done" || len(writes) != 0 {
		t.Fatalf("turn result left the original anchor thread: %+v", end)
	}
}

func TestMattermostPlanReaderContinuationKeepsCursorAndStopsOnMissingPost(t *testing.T) {
	sender, writes := newPlanTestSender(t,
		http.StatusCreated, http.StatusCreated, http.StatusTooManyRequests, http.StatusOK, http.StatusForbidden, http.StatusNotFound, http.StatusCreated)
	link := Link{ChannelID: "channel", ConversationID: "room"}
	links := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Seeded: true, Generation: "link"}}
	source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: 1}}
	plan := func(seq uint64, text string) conversation.Event {
		return planTestEvent(seq, conversation.Primary, "turn", []conversation.PlanItem{{Text: text, Status: conversation.PlanPending}})
	}
	source.events = []conversation.Event{plan(1, "first")}
	reader := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: links, link: link}, Sink: sender}
	if err := reader.Run(t.Context(), links.cursor); err != nil || links.cursor.Seq != 1 {
		t.Fatalf("initial checkpoint %d: %v", links.cursor.Seq, err)
	}
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ first")

	// A new reader resumes from the same cursor. It has no durable post ID,
	// so one continuation is allowed; later snapshots target that ID.
	source.current.EventSeq = 6
	source.events = append(source.events, plan(2, "continuation"), plan(3, "rate limited"), plan(4, "removed"), plan(5, "skip"),
		conversation.Event{Seq: 6, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "next reply"}})
	fresh := testEventSender(sender.worker, "channel")
	reader.Sink = &fresh
	if err := reader.Run(t.Context(), links.cursor); err != nil || links.cursor.Seq != 6 {
		t.Fatalf("resumed checkpoint %d: %v", links.cursor.Seq, err)
	}
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ continuation")
	const patch = "/api/v4/posts/post-2/patch"
	checkPlanWrite(t, writes, http.MethodPut, patch, "Codex", "- ☐ rate limited")
	checkPlanWrite(t, writes, http.MethodPut, patch, "Codex", "- ☐ rate limited")
	checkPlanWrite(t, writes, http.MethodPut, patch, "Codex", "- ☐ removed")
	if read := inboundReceive(t, writes); read.method != http.MethodGet || read.path != "/api/v4/posts/post-2" {
		t.Fatalf("missing Plan post was not verified: %s %s", read.method, read.path)
	}
	reply := inboundReceive(t, writes)
	if reply.method != http.MethodPost || reply.post.Message != "next reply" || len(writes) != 0 {
		t.Fatalf("the next event was blocked or Plan was recreated: %+v", reply)
	}
}

func TestMattermostPlanStopsBeforeWriteOnRelinkAndKeepsUncertainEditsUnconfirmed(t *testing.T) {
	sender, writes := newPlanTestSender(t, http.StatusCreated, http.StatusBadGateway, http.StatusNotFound)
	room := conversation.Conversation{ID: "room"}
	event := planTestEvent(1, conversation.Primary, "turn", []conversation.PlanItem{{Text: "first", Status: conversation.PlanPending}})
	sendPlanTestEvent(t, sender, room, event, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ first")

	event.Data["items"] = []conversation.PlanItem{{Text: "changed", Status: conversation.PlanCompleted}}
	check := sender.checkLink
	sender.checkLink = func(context.Context) error { return delivery.ErrLinkChanged }
	sendPlanTestEvent(t, sender, room, event, delivery.Refused)
	if len(writes) != 0 {
		t.Fatal("Plan was written after the link changed")
	}
	sender.checkLink = check
	sendPlanTestEvent(t, sender, room, event, delivery.Unconfirmed)
	const patch = "/api/v4/posts/post-1/patch"
	checkPlanWrite(t, writes, http.MethodPut, patch, "Codex", "- ☑ changed")
	checkPlanWrite(t, writes, http.MethodPut, patch, "Codex", "- ☑ changed")
	if len(writes) != 0 || sender.plans[conversation.Primary].closed {
		t.Fatal("an uncertain edit was treated as a definite refusal or created another post")
	}
}

func TestMattermostPlanKeepsAnAccessRefusalWhenReadDoesNotConfirmDeletion(t *testing.T) {
	sender, writes := newPlanTestSender(t, http.StatusCreated, http.StatusForbidden, http.StatusForbidden)
	room := conversation.Conversation{ID: "room"}
	event := planTestEvent(1, conversation.Primary, "turn", []conversation.PlanItem{{Text: "first", Status: conversation.PlanPending}})
	sendPlanTestEvent(t, sender, room, event, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ first")
	event.Data["items"] = []conversation.PlanItem{{Text: "changed", Status: conversation.PlanCompleted}}
	sendPlanTestEvent(t, sender, room, event, delivery.Refused)
	checkPlanWrite(t, writes, http.MethodPut, "/api/v4/posts/post-1/patch", "Codex", "- ☑ changed")
	if read := inboundReceive(t, writes); read.method != http.MethodGet || read.path != "/api/v4/posts/post-1" {
		t.Fatalf("edit refusal was not checked: %s %s", read.method, read.path)
	}
	if len(writes) != 0 || sender.plans[conversation.Primary].closed {
		t.Fatal("an access refusal advanced Plan as a deleted post")
	}
}

func TestMattermostPlanRetainedHistoryGapKeepsSameTurnAndAllowsLaterTurn(t *testing.T) {
	sender, writes := newPlanTestSender(t)
	room := conversation.Conversation{ID: "room"}
	states := []conversation.PlanItem{{Text: "current", Status: conversation.PlanPending}}
	first := planTestEvent(1, conversation.Primary, "before-gap", states)
	sendPlanTestEvent(t, sender, room, first, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ current")
	if result := sender.SendGap(t.Context(), room, delivery.Gap{From: 2, Through: 3}); result.Outcome != delivery.Delivered {
		t.Fatalf("retention gap notice not sent: %+v", result)
	}
	_ = inboundReceive(t, writes)
	first.Data["items"] = []conversation.PlanItem{{Text: "same card", Status: conversation.PlanCompleted}}
	sendPlanTestEvent(t, sender, room, first, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPut, "/api/v4/posts/post-1/patch", "Codex", "- ☑ same card")
	if result := sender.SendGap(t.Context(), room, delivery.Gap{From: 5, Through: 6}); result.Outcome != delivery.Delivered {
		t.Fatalf("retention gap notice not sent: %+v", result)
	}
	_ = inboundReceive(t, writes)
	later := planTestEvent(7, conversation.Primary, "after-gap", states)
	sendPlanTestEvent(t, sender, room, later, delivery.Delivered)
	checkPlanWrite(t, writes, http.MethodPost, "/api/v4/posts", "Codex", "- ☐ current")
}

func TestMattermostPlanRenderFitsWholeStepsAndEscapesText(t *testing.T) {
	sender := eventSender{postLimit: 155}
	identity := answerIdentity{prefix: "**Peer**\n\n", props: map[string]any{"from_webhook": "true"}}
	items := []conversation.PlanItem{
		{Text: "@channel [link](https://example.test)\n*row* ~general", Status: conversation.PlanCompleted},
		{Text: strings.Repeat("é🧪", 200), Status: conversation.PlanPending},
		{Text: "later", Status: conversation.PlanPending},
	}
	card, ok := sender.renderPlan(identity, items)
	want := "- ☑ @\u200bchannel \\[link\\](https\\://example.test) \\*row\\* \\~general\n… 2 steps hidden"
	if !ok || card.Text != want || !utf8.ValidString(card.Text) ||
		utf8.RuneCountInString(identity.prefix+card.Title+card.Text) > sender.postLimit || !propsFit(cardPost(identity, card)) {
		t.Fatalf("budgeted Plan = %q, want %q (ok %t)", card.Text, want, ok)
	}

	sender.postLimit = postPropsMaxUserRunes
	items[0].Text = "first"
	items[1].Text = strings.Repeat("\x01", postPropsMaxUserRunes/6+1)
	card, ok = sender.renderPlan(identity, items[:2])
	if !ok || card.Text != "- ☑ first\n… 1 step hidden" || !propsFit(cardPost(identity, card)) {
		t.Fatalf("Plan exceeded serialized props or did not count hidden steps: %q", card.Text)
	}
}

type planTestWrite struct {
	method, path string
	post         post
}

func newPlanTestSender(t *testing.T, statuses ...int) (*eventSender, <-chan planTestWrite) {
	t.Helper()
	var count atomic.Int32
	writes := make(chan planTestWrite, 20)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.Method != http.MethodGet {
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Errorf("decode Plan write: %v", err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		n := int(count.Add(1))
		writes <- planTestWrite{req.Method, req.URL.Path, p}
		status := http.StatusOK
		if n <= len(statuses) {
			status = statuses[n-1]
		}
		if status == http.StatusTooManyRequests {
			out.Header().Set("Retry-After", "0")
		}
		out.WriteHeader(status)
		if status < 300 {
			p.ID = fmt.Sprintf("post-%d", n)
			_ = json.NewEncoder(out).Encode(p)
		} else if req.Method == http.MethodGet && status == http.StatusNotFound {
			_ = json.NewEncoder(out).Encode(map[string]string{"id": missingPostError})
		}
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	return &sender, writes
}

func planTestEvent(seq uint64, role conversation.Role, turn string, items []conversation.PlanItem) conversation.Event {
	return conversation.Event{ConversationID: "room", Seq: seq, Type: conversation.EventAgentTodo, Agent: "codex", Role: role,
		Generation: 1, ExecutionID: "execution", TurnID: turn, Full: true, Data: map[string]any{"items": items}}
}

func turnPlanTestEvent(event conversation.Event, phase string) conversation.Event {
	event.Type = conversation.EventAgentTurn
	event.Data = map[string]any{"phase": phase, "status": "completed"}
	return event
}

func sendPlanTestEvent(t *testing.T, sender *eventSender, room conversation.Conversation, event conversation.Event, want delivery.Outcome) {
	t.Helper()
	if result := sender.SendEvent(t.Context(), room, event); result.Outcome != want {
		t.Fatalf("event %v: want %v, got %+v", event.Data, want, result)
	}
}

func checkPlanWrite(t *testing.T, writes <-chan planTestWrite, method, path, author, text string) {
	t.Helper()
	got := inboundReceive(t, writes)
	card := decodeBudgetTestCard(t, got.post)
	if got.method != method || got.path != path || got.post.Message != "" || got.post.Props["override_username"] != author ||
		card.Title != "Plan" || card.Text != text {
		t.Fatalf("Plan write = %+v; want %s %s with author %q and text %q", got, method, path, author, text)
	}
	if method == http.MethodPost && (got.post.PendingPostID == "" || got.post.RootID != "") {
		t.Fatal("Plan must be a root post with a pending post ID")
	}
}
