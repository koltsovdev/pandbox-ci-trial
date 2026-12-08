package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type toolFixtureWrite struct {
	post
	method, path string
}

func TestMattermostUpdatesExistingToolForItsProcessStreamAndEnd(t *testing.T) {
	writes := make(chan toolFixtureWrite, 10)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("could not decode %s %s", req.Method, req.URL.Path)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		p.ID = p.PendingPostID
		writes <- toolFixtureWrite{post: p, method: req.Method, path: req.URL.Path}
		_ = json.NewEncoder(out).Encode(p)
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	clockCtx, stopClocks := context.WithCancel(t.Context())
	sender.toolClockCtx = clockCtx
	defer func() { stopClocks(); sender.toolClocks.Wait() }()
	sender.placement.SetAnchor(conversation.Primary, "primary-anchor")
	sender.placement.SetAnchor(conversation.Peer, "peer-anchor")
	current := noticePair()
	current.Status = conversation.StatusActive
	send := func(event conversation.Event) delivery.Result { return sender.SendEvent(t.Context(), current, event) }
	for _, role := range []conversation.Role{conversation.Primary, conversation.Peer} {
		event := conversation.Event{Seq: 1, Type: conversation.EventAgentTool, Role: role, Generation: 1, ExecutionID: string(role) + "-exec", TurnID: "turn",
			Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Read", "input": "input"}}
		if result := send(event); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
	}
	primary, peer := inboundReceive(t, writes), inboundReceive(t, writes)
	for _, created := range []toolFixtureWrite{primary, peer} {
		if created.ID == "" || created.method != http.MethodPost || created.RootID == "" {
			t.Fatalf("missing existing tool card: %+v", created)
		}
	}
	stream := conversation.Event{Type: conversation.EventAgentStream, Role: conversation.Primary, Generation: 1, ExecutionID: "primary-exec",
		At: time.Date(2026, 11, 23, 1, 2, 3, 0, time.UTC), Data: map[string]any{"state": "reconnecting"}}
	_ = send(stream)
	tool := sender.toolPosts[sender.toolPostKeys(conversation.Primary)[0]]
	sender.paintToolClock(tool, stream.At)
	checkToolCardUpdate(t, inboundReceive(t, writes), primary, cardInfo, "connection to the agent lost since 01:02:03 UTC")
	_ = send(stream)
	sender.paintToolClock(tool, stream.At)
	if len(writes) != 0 {
		t.Fatal("the repeated stream state wrote again")
	}
	stream.Data["state"] = "attached"
	_ = send(stream)
	sender.paintToolClock(tool, stream.At)
	checkToolCardUpdate(t, inboundReceive(t, writes), primary, cardInfo, "in progress")
	if len(writes) != 0 {
		t.Fatal("updating primary's stream touched the peer or created another post")
	}
	next := conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary, Generation: 2, ExecutionID: "next-primary",
		Data: map[string]any{"text": "New generation"}}
	if result := send(next); result.Outcome != delivery.Delivered {
		t.Fatal(result)
	}
	checkToolCardUpdate(t, inboundReceive(t, writes), primary, endedToolColor, "ended without an outcome")
	if p := inboundReceive(t, writes); p.method != http.MethodPost || p.RootID != "" || p.Message != "New generation" {
		t.Fatalf("next event did not follow the confirmed tool close: %+v", p)
	}
	if len(writes) != 0 || len(sender.toolPosts) != 1 || sender.placement.Anchor(conversation.Peer) != peer.RootID {
		t.Fatalf("primary's generation disturbed the peer: %v, anchors %v, writes %d", sender.toolPosts, sender.placement, len(writes))
	}
}

func checkToolCardUpdate(t *testing.T, write, original toolFixtureWrite, color, footer string) {
	t.Helper()
	if write.method != http.MethodPut || write.path != fmt.Sprintf("/api/v4/posts/%s/patch", original.ID) || write.Message != original.Message ||
		write.Props["override_icon_url"] != original.Props["override_icon_url"] || write.Props["override_username"] != original.Props["override_username"] {
		t.Fatalf("update replaced the post or author: %+v, original %+v", write, original)
	}
	cards, ok := write.Props["attachments"].([]any)
	if !ok || len(cards) != 1 {
		t.Fatalf("update did not keep the tool card: %+v", write.Props)
	}
	card, ok := cards[0].(map[string]any)
	gotFooter, _ := card["footer"].(string)
	if !ok || card["color"] != color || gotFooter != footer {
		t.Fatalf("tool card = %v, want color %q, footer %q", card, color, footer)
	}
}

func TestMattermostOrphanToolUsesNoticeOnlyAfterDefiniteEditWindow(t *testing.T) {
	for _, lostAck := range []bool{false, true} {
		t.Run(fmt.Sprint("lost_ack=", lostAck), func(t *testing.T) {
			writes := make(chan toolFixtureWrite, 8)
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var p post
				if json.NewDecoder(req.Body).Decode(&p) != nil {
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				p.ID = p.PendingPostID
				writes <- toolFixtureWrite{post: p, method: req.Method, path: req.URL.Path}
				if req.Method == http.MethodPut {
					patches++
					if lostAck && patches == 1 {
						out.WriteHeader(http.StatusBadGateway)
						return
					}
					out.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(out).Encode(map[string]string{"id": postEditTimeLimitError})
					return
				}
				_ = json.NewEncoder(out).Encode(p)
			}))
			t.Cleanup(server.Close)
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
			sender := testEventSender(w, "channel")
			sender.placement.SetAnchor(conversation.Primary, "original-anchor")
			current := noticePair()
			event := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Generation: 1, ExecutionID: "old", TurnID: "old-turn",
				Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Read"}}
			if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered {
				t.Fatal(result)
			}
			old := inboundReceive(t, writes)
			next := conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary, Generation: 2, ExecutionID: "new",
				Data: map[string]any{"text": "New text"}}
			result := sender.SendEvent(t.Context(), current, next)
			checkToolCardUpdate(t, inboundReceive(t, writes), old, endedToolColor, "ended without an outcome")
			if lostAck {
				checkToolCardUpdate(t, inboundReceive(t, writes), old, endedToolColor, "ended without an outcome")
				if result.Outcome != delivery.Unconfirmed || len(writes) != 0 {
					t.Fatalf("ambiguous update allowed another post: %+v, writes=%d", result, len(writes))
				}
				return
			}
			notice, reply := inboundReceive(t, writes), inboundReceive(t, writes)
			if payload, _ := json.Marshal(notice.Props); result.Outcome != delivery.Delivered || notice.ID == "" || notice.RootID != old.RootID ||
				!strings.Contains(string(payload), "Delivery notice") || !strings.Contains(string(payload), postEditTimeLimitError) ||
				reply.RootID != "" || reply.Message != "New text" || len(writes) != 0 {
				t.Fatalf("confirmed notice did not precede later output: %+v, %+v, %+v", result, notice, reply)
			}
		})
	}
}
