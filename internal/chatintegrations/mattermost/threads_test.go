package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type threadWrite struct {
	post
	path string
}

func TestMattermostSoloAnchorsKeepToolsUnderTextAcrossRootCards(t *testing.T) {
	writes := make(chan threadWrite, 20)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
			t.Errorf("decode write: %v", err)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		p.ID = fmt.Sprintf("post-%d", len(writes)+1)
		writes <- threadWrite{post: p, path: req.URL.Path}
		if req.Method == http.MethodPut {
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	current := conversation.Conversation{ID: "room"}
	for _, event := range []conversation.Event{
		threadText(conversation.Primary, "Answer"),
		threadTool(conversation.Primary, "a", "started"),
		threadTool(conversation.Primary, "b", "started"),
		{Type: conversation.EventAgentReasoning, Role: conversation.Primary, Data: map[string]any{"text": "Thinking text"}},
		{Type: conversation.EventAgentCompact, Role: conversation.Primary, Data: map[string]any{"trigger": "auto"}},
		threadTool(conversation.Primary, "c", "started"),
		{Type: conversation.EventUserInput, Role: conversation.Primary},
		{Type: conversation.EventAgentReasoning, Role: conversation.Primary, Data: map[string]any{"text": "Still thinking"}},
		{Type: conversation.EventAgentCompact, Role: conversation.Primary, Data: map[string]any{"trigger": "auto"}},
		threadTool(conversation.Primary, "d", "started"),
		threadTool(conversation.Primary, "a", "completed"),
		threadTool(conversation.Primary, "e", "started"),
		threadTurn(conversation.Primary, "turn", "completed", "interrupted"),
		threadTurn(conversation.Primary, "other", "completed", "completed"),
	} {
		if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered && result.Outcome != delivery.Ignored {
			t.Fatalf("could not deliver %s: %+v", event.Type, result)
		}
	}
	expected := []struct{ text, root string }{
		{"Answer", ""},
		{"🔧 Read", "post-1"}, {"🔧 Read", "post-1"},
		{"Thinking", ""}, {"Context compacted", ""}, {"🔧 Read", "post-4"},
		{"Thinking", ""}, {"Context compacted", ""},
		{"🔧 Read", "post-7"},
		{"🔧 Read", ""}, {"🔧 Read", "post-1"},
		{"🔧 Read", "post-7"}, {"Interrupted", "post-7"}, {"Done", ""},
	}
	if len(writes) != len(expected) {
		t.Fatalf("got %d writes, want %d", len(writes), len(expected))
	}
	for i, want := range expected {
		got := inboundReceive(t, writes)
		title := got.Message
		if got.Props["attachments"] != nil {
			title = decodeBudgetTestCard(t, got.post).Title
		}
		wantPath := "/api/v4/posts"
		if i == 9 {
			wantPath = "/api/v4/posts/post-2/patch"
		}
		if !strings.HasPrefix(title, want.text) || got.RootID != want.root || got.path != wantPath {
			t.Errorf("write %d = %q under %q at %q, want %q under %q at %q", i, title, got.RootID, got.path, want.text, want.root, wantPath)
		}
	}
}

func threadText(role conversation.Role, text string) conversation.Event {
	return conversation.Event{Type: conversation.EventAgentText, Role: role, Data: map[string]any{"text": text}}
}

func threadTool(role conversation.Role, id, phase string) conversation.Event {
	return conversation.Event{Type: conversation.EventAgentTool, Role: role, Generation: 1, ExecutionID: "exec", TurnID: "turn",
		Data: map[string]any{"tool_id": id, "phase": phase, "name": "Read", "input": "file"}}
}

func threadTurn(role conversation.Role, id, phase, status string) conversation.Event {
	return conversation.Event{Type: conversation.EventAgentTurn, Role: role, Generation: 1, ExecutionID: "exec", TurnID: id,
		Data: map[string]any{"phase": phase, "status": status}}
}

type threadConversations struct{ inboundConversations }

func (c threadConversations) Get(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	room, err := c.inboundConversations.Get(ctx, owner, id)
	room.Participants = []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "high"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}},
	}
	return room, err
}

func TestMattermostPairAnchorsAndThreadReplies(t *testing.T) {
	writes := make(chan threadWrite, 48)
	var mu sync.Mutex
	posts := make(map[string]post)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		encode := json.NewEncoder(out).Encode
		switch req.URL.Path {
		case "/api/v4/channels/room":
			_ = encode(channel{ID: "room", Type: "P"})
		case "/api/v4/channels/room/members/new-owner", "/api/v4/channels/room/members/new-bot", "/api/v4/posts/controls/patch":
			_ = encode(post{ID: "controls"})
		case "/api/v4/config/client":
			_ = encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/posts":
			var p post
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Errorf("decode post: %v", err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
			if p.Message == "Pandbox" {
				_ = encode(post{ID: "controls"})
				return
			}
			mu.Lock()
			p.ID, p.UserID = fmt.Sprintf("post-%d", len(posts)+1), "new-bot"
			posts[p.ID] = p
			mu.Unlock()
			writes <- threadWrite{post: p, path: req.URL.Path}
			_ = encode(p)
		default:
			id := strings.TrimPrefix(req.URL.Path, "/api/v4/posts/")
			if req.Method == http.MethodGet {
				mu.Lock()
				p, ok := posts[id]
				mu.Unlock()
				if ok {
					_ = encode(p)
				} else {
					http.NotFound(out, req)
				}
				return
			}
			id = strings.TrimSuffix(id, "/patch")
			var p post
			if req.Method != http.MethodPut || json.NewDecoder(req.Body).Decode(&p) != nil {
				t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
			writes <- threadWrite{post: p, path: id}
			_ = encode(p)
		}
	}))
	defer server.Close()
	input := make(chan conversation.SendRequest, 8)
	source := threadConversations{inboundConversations{input: input}}
	w := connectMembershipTestWorker(t, New(Dependencies{Links: inboundLinks{}, Conversations: source}), server.URL)
	r := w.room("room")
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: "room-conversation"}
	if err := w.resumeReader(t.Context(), r, link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	current, _ := source.Get(t.Context(), w.owner, link.ConversationID)
	sender := testEventSender(w, link.ChannelID)
	sender.generation, sender.routes = r.output.Reader.Generation, &r.output.Reader.Data
	send := func(event conversation.Event) {
		t.Helper()
		if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered && result.Outcome != delivery.Ignored {
			t.Fatalf("could not deliver %s: %+v", event.Type, result)
		}
	}
	send(threadTurn(conversation.Primary, "turn", "started", ""))
	send(threadText(conversation.Primary, "primary text"))
	primary := inboundReceive(t, writes)
	send(threadTurn(conversation.Peer, "peer-turn", "started", ""))
	send(threadText(conversation.Peer, "peer text to nobody"))
	working, peerText := inboundReceive(t, writes), inboundReceive(t, writes)
	if primary.RootID != "" || working.RootID != "" || !strings.HasSuffix(working.Message, "Working…") || peerText.RootID != working.ID {
		t.Fatalf("pair anchors: %+v %+v %+v", primary, working, peerText)
	}
	send(threadTurn(conversation.Primary, "turn", "started", ""))
	send(threadTool(conversation.Primary, "a", "started"))
	send(threadTool(conversation.Peer, "b", "started"))
	if p, q := inboundReceive(t, writes), inboundReceive(t, writes); p.RootID != primary.ID || q.RootID != working.ID {
		t.Fatalf("duplicate start or other agent moved the anchors: primary=%+v peer=%+v", p, q)
	}
	send(threadTurn(conversation.Primary, "turn", "completed", "failed"))
	failed := inboundReceive(t, writes)
	if failed.RootID != "" || decodeBudgetTestCard(t, failed.post).Title != "Turn failed" {
		t.Fatalf("failure was not a root card: %+v", failed)
	}
	send(threadText(conversation.Primary, "idle primary"))
	_ = inboundReceive(t, writes)
	send(conversation.Event{Type: conversation.EventMessage, Role: conversation.Peer, Data: map[string]any{
		"message_id": "partner-message", "text": "Talk to primary", "from": "peer", "to": "primary",
	}})
	partner := inboundReceive(t, writes)
	send(conversation.Event{Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "partner-message"}})
	updated := inboundReceive(t, writes)
	if partner.RootID != "" || !strings.Contains(partner.Message, "Claude Opus 5.5 · High → Codex GPT-6.2 Sol · High** · _accepted by Pandbox_") ||
		updated.path != partner.ID || !strings.HasSuffix(updated.Message, "_delivered_\n\nTalk to primary") ||
		updated.Props[threadGenerationProp] != sender.generation {
		t.Fatalf("partner message or delivery patch is wrong: %+v %+v", partner, updated)
	}
	if sender.placement.Anchor(conversation.Primary) != "" {
		t.Fatal("confirmed delivery left the idle recipient's previous anchor active")
	}
	send(threadTool(conversation.Peer, "c", "started"))
	if p := inboundReceive(t, writes); p.RootID != partner.ID {
		t.Fatalf("partner message was not the peer anchor: %+v", p)
	}
	send(threadTurn(conversation.Primary, "fresh-turn", "started", ""))
	send(threadText(conversation.Primary, "another primary root"))
	latestPrimary := inboundReceive(t, writes)
	send(conversation.Event{Type: conversation.EventMessage, Role: conversation.Peer, Data: map[string]any{
		"message_id": "during-turn", "text": "While the primary works", "from": "peer", "to": "primary",
	}})
	_ = inboundReceive(t, writes)
	send(conversation.Event{Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "during-turn"}})
	_ = inboundReceive(t, writes)
	if sender.placement.Anchor(conversation.Primary) != latestPrimary.ID {
		t.Fatal("confirmed delivery reset the active recipient's anchor")
	}
	send(conversation.Event{Type: conversation.EventUserInput, Role: conversation.Primary})
	send(threadTool(conversation.Peer, "d", "started"))
	fresh, tool := inboundReceive(t, writes), inboundReceive(t, writes)
	if fresh.ID == working.ID || fresh.RootID != "" || tool.RootID != fresh.ID {
		t.Fatalf("user input did not end both anchors: %+v %+v", fresh, tool)
	}
	send(threadTool(conversation.Primary, "e", "started"))
	fresh, tool = inboundReceive(t, writes), inboundReceive(t, writes)
	if fresh.ID == latestPrimary.ID || fresh.RootID != "" || tool.RootID != fresh.ID {
		t.Fatalf("unexpected primary anchor after reset: %+v %+v", fresh, tool)
	}

	reply := func(root string) {
		p := post{ID: "reply-" + root, ChannelID: r.id, UserID: "new-owner", RootID: root, Message: "reply"}
		mu.Lock()
		posts[p.ID] = p
		mu.Unlock()
		w.onPost(r, p)
	}
	reply(working.ID)
	reply(primary.ID)
	if a, b := inboundReceive(t, input), inboundReceive(t, input); a.To != conversation.Peer || b.To != conversation.Primary {
		t.Fatalf("chat routed to the wrong roles: %+v %+v", a, b)
	}
	r.output.Stop() // the stored root must authorize input without any reader
	reply(partner.ID)
	if got := inboundReceive(t, input); got.To != conversation.Peer || got.ConversationID != current.ID || r.output.Reader != nil {
		t.Fatalf("stored role marker did not route input without a reader: %+v", got)
	}
	for name, alter := range map[string]func(*post){
		"wrong-bot":      func(p *post) { p.UserID = "other-user" },
		"wrong-channel":  func(p *post) { p.ChannelID = "other-room" },
		"wrong-link":     func(p *post) { p.Props[threadConversationProp] = "other-conversation" },
		"old-generation": func(p *post) { p.Props[threadGenerationProp] = "old-generation" },
		"missing-role":   func(p *post) { delete(p.Props, threadRoleProp) },
		"reply-not-root": func(p *post) { p.RootID = partner.ID },
	} {
		mu.Lock()
		candidate := partner.post
		candidate.ID = name
		candidate.Props = map[string]any{
			threadConversationProp: current.ID, threadGenerationProp: sender.generation, threadRoleProp: "peer",
		}
		alter(&candidate)
		posts[name] = candidate
		mu.Unlock()
		reply(name)
	}
	reply("unreachable")
	if before := len(writes); before != 7 || len(input) != 0 {
		t.Fatalf("unconfirmed routes: %d refusals, %d admissions", before, len(input))
	}
	for range 7 {
		if notice := inboundReceive(t, writes); !strings.Contains(notice.Message, "Your reply was not sent.") {
			t.Fatalf("wrong thread refusal: %+v", notice)
		}
	}
}

func TestMattermostSplitTextKeepsEveryPartInTheFirstConfirmedThread(t *testing.T) {
	synctest.Test(t, checkMattermostSplitTextKeepsEveryPartInTheFirstConfirmedThread)
}

func checkMattermostSplitTextKeepsEveryPartInTheFirstConfirmedThread(t *testing.T) {
	var attempts []post
	server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		_ = json.NewDecoder(req.Body).Decode(&p)
		attempts = append(attempts, p)
		switch p.Message {
		case "abcd":
			out.WriteHeader(http.StatusRequestEntityTooLarge)
		case "efgh":
			if len(attempts) == 4 {
				out.WriteHeader(http.StatusBadGateway)
				return
			}
			fallthrough
		default:
			p.ID = fmt.Sprintf("confirmed-%d", len(attempts))
			_ = json.NewEncoder(out).Encode(p)
		}
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: pipeClient(server, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "room")
	sender.postLimit = 4
	if result := sender.SendEvent(t.Context(), conversation.Conversation{ID: "room"}, threadText(conversation.Primary, "abcdefgh")); result.Outcome != delivery.Delivered {
		t.Fatal(result)
	}
	messages := []string{}
	for _, p := range attempts {
		messages = append(messages, p.Message)
	}
	if !slices.Equal(messages, []string{"abcd", "ab", "cd", "efgh", "efgh"}) {
		t.Fatalf("attempts: %+v", attempts)
	}
	if attempts[0].RootID != "" || attempts[1].RootID != "" || sender.placement.Anchor(conversation.Primary) != "confirmed-2" {
		t.Fatalf("first confirmed part was not the root: %+v", attempts)
	}
	for _, p := range attempts[2:] {
		if p.RootID != "confirmed-2" || p.PendingPostID == "" {
			t.Fatalf("split lost the thread or pending ID: %+v", p)
		}
	}
	if attempts[2].PendingPostID == attempts[3].PendingPostID || attempts[3].PendingPostID != attempts[4].PendingPostID {
		t.Fatalf("split parts or retries changed the write identity: %+v", attempts)
	}
}

func TestMattermostReplacesOnlyAConfirmedDeletedAnchor(t *testing.T) {
	for _, tc := range []struct {
		name            string
		first           int
		rootStatus      int
		rootError       string
		want            delivery.Outcome
		wantReplacement bool
	}{
		{"deleted", 400, 404, missingPostError, delivery.Delivered, true},
		{"unconfirmed deletion", 400, 404, "proxy.not_found", delivery.Refused, false},
		{"root still exists", 400, 200, "", delivery.Refused, false},
		{"root lookup denied", 400, 403, "", delivery.Refused, false},
		{"lost child ACK before root error", 502, 404, missingPostError, delivery.Unconfirmed, false},
	} {
		t.Run(tc.name, withVirtualTime(func(t *testing.T) {
			var writes []post
			var reads int
			server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				encode := json.NewEncoder(out).Encode
				if req.URL.Path == "/api/v4/posts/deleted-root" && req.Method == http.MethodGet {
					reads++
					out.WriteHeader(tc.rootStatus)
					_ = encode(map[string]string{"id": tc.rootError})
					return
				}
				var p post
				if req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				writes = append(writes, p)
				if p.RootID == "deleted-root" {
					if len(writes) == 1 && tc.first == 502 {
						out.WriteHeader(tc.first)
						return
					}
					out.WriteHeader(http.StatusBadRequest)
					_ = encode(map[string]string{"id": invalidRootError})
					return
				}
				p.ID = "new-root"
				_ = encode(p)
			}))
			defer server.Close()
			w := &worker{ctx: t.Context(), client: pipeClient(server, "bot"), service: New(Dependencies{})}
			sender := testEventSender(w, "room")
			sender.setAnchor(conversation.Primary, "deleted-root")
			result := sender.SendEvent(t.Context(), conversation.Conversation{ID: "room"}, threadTool(conversation.Primary, "new", "started"))
			if result.Outcome != tc.want || result.Permanent || result.PartiallyDelivered {
				t.Fatalf("root error returned %+v, want outcome %v only", result, tc.want)
			}
			switch {
			case tc.wantReplacement:
				if reads != 1 || len(writes) != 3 || writes[1].RootID != "" || writes[1].Message != "Working…" ||
					writes[2].RootID != "new-root" || writes[2].PendingPostID == writes[0].PendingPostID {
					t.Fatalf("deleted root was not replaced exactly once: %+v, reads=%d", writes, reads)
				}
			case tc.first == 502:
				if reads != 0 || len(writes) != 2 || writes[0].PendingPostID != writes[1].PendingPostID ||
					writes[1].RootID != "deleted-root" {
					t.Fatalf("ambiguous child write changed its route or duplicate ID: %+v, reads=%d", writes, reads)
				}
			default:
				if reads != 1 || len(writes) != 1 {
					t.Fatalf("unconfirmed deletion caused replacement: %+v, reads=%d", writes, reads)
				}
			}
		}))
	}
}

func TestMattermostRefusedTurnSummaryEndsItsAnchor(t *testing.T) {
	var writes []post
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		_ = json.NewDecoder(req.Body).Decode(&p)
		writes = append(writes, p)
		if len(writes) == 2 {
			if p.RootID != "old-answer" || decodeBudgetTestCard(t, p).Title != "Done" {
				t.Errorf("turn summary was sent to the wrong root: %+v", p)
			}
			out.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		p.ID = fmt.Sprintf("confirmed-%d", len(writes))
		if len(writes) == 1 {
			p.ID = "old-answer"
		}
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	events := []conversation.Event{
		threadTurn(conversation.Primary, "turn", "started", ""),
		threadText(conversation.Primary, "Previous answer"),
		threadTurn(conversation.Primary, "turn", "completed", "completed"),
		threadTool(conversation.Primary, "next", "started"),
	}
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: 4}, events: events}
	store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	replay := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: &sender}
	if err := replay.Run(t.Context(), store.cursor); err != nil || store.cursor.Seq != 4 {
		t.Fatalf("turn refusal did not advance after its notice: cursor=%+v error=%v", store.cursor, err)
	}
	if len(writes) != 5 || !strings.Contains(writes[2].Message, "could not deliver conversation event 3 in full") ||
		writes[2].RootID != "" || writes[3].Message != "Working…" || writes[3].RootID != "" || writes[4].RootID != "confirmed-4" {
		t.Fatalf("the next tool reused the ended turn's anchor: %+v", writes)
	}
	if _, open := sender.placement.OpenTurn(conversation.Primary); open {
		t.Fatal("refused completion left its turn open")
	}
}

func TestMattermostThreadRouteCacheKeepsRecentRoots(t *testing.T) {
	var cache threadRoutes
	for i := range threadRouteLimit + 1 {
		cache.remember(fmt.Sprint(i), conversation.Peer)
	}
	if len(cache.roots) != threadRouteLimit || cache.role("0").Valid() ||
		cache.role(fmt.Sprint(threadRouteLimit)) != conversation.Peer {
		t.Fatalf("unexpected route cache after rollover: %d entries", len(cache.roots))
	}
	cache.forget("1")
	cache.remember("1", conversation.Primary)
	if got := cache.role("1"); got != conversation.Primary {
		t.Fatalf("a forgotten slot kept the old role: %q", got)
	}
}

func TestMattermostMessageFilterFinishesVisibleToolAndAdvancesCheckpoint(t *testing.T) {
	for _, filter := range []bool{false, true} {
		name := "all visible"
		if filter {
			name = "mid-turn hide Peer and Tool calls"
		}
		t.Run(name, func(t *testing.T) {
			writes := make(chan threadWrite, 24)
			var w *worker
			var mu sync.Mutex
			saved := make(map[string]post)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if req.Method == http.MethodGet {
					id := strings.TrimPrefix(req.URL.Path, "/api/v4/posts/")
					if p, found := saved[id]; found {
						_ = json.NewEncoder(out).Encode(p)
						return
					}
					t.Errorf("unexpected history request: %s", req.URL.Path)
					out.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				var p post
				if json.NewDecoder(req.Body).Decode(&p) != nil {
					out.WriteHeader(http.StatusBadRequest)
					t.Error("unexpected request:", req.Method, req.URL.Path)
					return
				}
				if req.Method == http.MethodPost {
					p.ID = fmt.Sprintf("post-%d", len(saved)+1)
					p.UserID = "bot"
					saved[p.ID] = p
				}
				writes <- threadWrite{post: p, path: req.URL.Path}
				if filter && strings.HasSuffix(p.Message, "Filtering starts here.") {
					w.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools})
				}
				if strings.HasSuffix(p.Message, "Back to all messages.") {
					w.presentation.Store(&installation.ChatPresentation{})
				}
				_ = json.NewEncoder(out).Encode(p)
			}))
			defer server.Close()
			w = &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{}), identityResult: identitySupported,
				config: credentials.MattermostConfig{BotID: "bot"}}
			sender := testEventSender(w, "channel")
			sender.generation = "link"
			replay := filterReplaySink(&sender, &replayWrites{receipts: map[deliveryWriteKey]*postReceipt{}, threadRoots: map[deliveryWriteKey]replayThread{}})
			events := []conversation.Event{
				threadText(conversation.Primary, "Build started."),
				threadTool(conversation.Primary, "visible", "started"),
				threadText(conversation.Primary, "Filtering starts here."),
				threadTool(conversation.Primary, "visible", "completed"),
				threadTool(conversation.Primary, "hidden", "started"),
				threadTool(conversation.Primary, "hidden", "completed"),
				{Type: conversation.EventAgentReasoning, Role: conversation.Peer, Data: map[string]any{"text": "Checking the details."}},
				threadText(conversation.Peer, "The peer checked the result."),
				threadText(conversation.Primary, "Back to all messages."),
				threadText(conversation.Peer, "The peer confirmed the result."),
			}
			events[3].Data["output"] = "This completion output is filtered."
			for i := range events {
				events[i].Seq = uint64(i + 1)
				events[i].Agent = "codex"
			}
			source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: uint64(len(events)),
				Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}}}, events: events}
			store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
			reader := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: replay}
			for range 2 {
				if err := reader.Run(t.Context(), store.cursor); err != nil || store.cursor.Seq != uint64(len(events)) {
					t.Fatalf("checkpoint=%+v, error=%v", store.cursor, err)
				}
			}
			var creates, edits []string
			var thinkingRoot, fallbackRoot, replyRoot string
			for len(writes) > 0 {
				p := <-writes
				display := p.Message
				if p.Props["attachments"] != nil {
					card := decodeBudgetTestCard(t, p.post)
					display = card.Title
					if card.Footer != "" {
						display += " · " + card.Footer
					}
					if len(card.Fields) != 0 && strings.Contains(fmt.Sprint(card.Fields), "completion output") && filter {
						t.Fatalf("filtered tool output reached existing card: %+v", card)
					}
				}
				t.Logf("%s %q", p.path, display)
				if strings.HasSuffix(p.path, "/patch") {
					edits = append(edits, display)
				} else {
					creates = append(creates, display)
				}
				switch {
				case strings.Contains(display, "Thinking"):
					thinkingRoot = p.ID
				case strings.Contains(display, "Working…"):
					fallbackRoot = p.ID
				case strings.Contains(display, "The peer confirmed the result."):
					replyRoot = p.RootID
				}
			}
			expectedRoot := thinkingRoot
			if filter {
				expectedRoot = fallbackRoot
			}
			if replyRoot == "" || replyRoot != expectedRoot {
				t.Fatalf("visible Peer reply used %q, expected root %q", replyRoot, expectedRoot)
			}
			if len(edits) == 0 || filter && (len(edits) != 1 || !strings.HasSuffix(edits[0], "Finished")) {
				t.Fatalf("existing running card was not finished in place: %q", edits)
			}
			rendered := strings.Join(creates, "\n")
			for _, visible := range []string{"Build started.", "Filtering starts here.", "Back to all messages.", "The peer confirmed the result."} {
				if strings.Count(rendered, visible) != 1 {
					t.Fatalf("%q was lost or replayed: %q", visible, creates)
				}
			}
			for _, content := range []string{"The peer checked the result.", "Thinking"} {
				if strings.Contains(rendered, content) == filter {
					t.Fatalf("wrong visibility for %q: %q", content, creates)
				}
			}
			if count := strings.Count(rendered, "🔧 Read"); count != 2 && !filter || count != 1 && filter {
				t.Fatalf("hidden tool produced a new post: %q", creates)
			}
		})
	}
}

func filterReplaySink(sender *eventSender, writes *replayWrites) replaySink {
	return replaySink{eventSender: sender, writes: writes, key: deliveryWriteKey{
		link: Link{ChannelID: "channel", ConversationID: "room"}, generation: "link", botID: "bot",
	}}
}
