package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestReaderDoesNotAdvancePastAnUnconfirmedSplit(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		t.Run(fmt.Sprintf("502 then %d", code), withVirtualTime(func(t *testing.T) { checkUnconfirmedSplit(t, code) }))
	}
}

func checkUnconfirmedSplit(t *testing.T, code int) {
	t.Helper()
	posts := make(chan post, 8)
	retries := 0
	server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("unexpected request for %s", req.URL.Path)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		posts <- p
		switch p.Message {
		case "abcd":
			out.WriteHeader(http.StatusRequestEntityTooLarge)
		case "cd":
			retries++
			if retries == 1 {
				out.WriteHeader(http.StatusBadGateway)
			} else {
				out.WriteHeader(code)
			}
		default:
			_ = json.NewEncoder(out).Encode(post{ID: "confirmed"})
		}
	}))
	defer server.Close()
	conversations := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: 13}, wake: make(chan struct{})}
	conversations.publish(11, "complete event")
	conversations.publish(12, "abcd")
	conversations.publish(13, "next")
	w := &worker{ctx: t.Context(), client: pipeClient(server, "bot"),
		service: New(Dependencies{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})}
	sender := &eventSender{worker: w, channelID: "channel", postLimit: 1024, pacer: delivery.NewPacer(0, nil), checkLink: activeOutputContext}
	store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "link", Seq: 10, Seeded: true}}
	replay := delivery.Reader{ConversationID: "room", Source: conversations, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: sender}
	err := replay.Run(t.Context(), store.cursor)
	var blocked *delivery.Blocked
	if after := store.cursor.Seq; !errors.As(err, &blocked) || blocked.Outcome != delivery.Unconfirmed || after != 11 {
		t.Fatalf("cursor=%d, error=%v", after, err)
	}
	if len(posts) != 5 {
		t.Fatalf("got %d posts, want complete event, parent, first half, two attempts of second half", len(posts))
	}
	complete, parent, first, second, retry := <-posts, <-posts, <-posts, <-posts, <-posts
	if complete.Message != "complete event" || parent.Message != "abcd" || first.Message != "ab" || second.Message != "cd" ||
		second.PendingPostID == "" || second.PendingPostID != retry.PendingPostID ||
		first.PendingPostID == second.PendingPostID || parent.PendingPostID == second.PendingPostID {
		t.Fatalf("wrong split sequence: %+v %+v %+v %+v %+v", complete, parent, first, second, retry)
	}
}

func TestMattermostPermanentRefusalAfterPartialDelivery(t *testing.T) {
	const notice = "Pandbox could not deliver conversation event 1 in full. Open Pandbox to check this room.\nhttps://pandbox.example"
	for _, test := range []struct {
		name        string
		partStatus  int
		noticeReply post
		noticeCode  int
		outcome     delivery.Outcome
	}{
		{"confirmed notice", 413, post{ID: "notice"}, 201, delivery.Delivered},
		{"refused notice", 413, post{}, 413, delivery.Refused},
		{"notice with missing identifier", 413, post{}, 201, delivery.Unconfirmed},
		{"unclassified 400", 400, post{}, 0, delivery.Refused},
	} {
		t.Run(test.name, func(t *testing.T) {
			writes := make(chan post, 12)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var p post
				if req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
					t.Errorf("unexpected write %s", req.URL.Path)
					http.NotFound(out, req)
					return
				}
				writes <- p
				switch p.Message {
				case "abcd", "cd":
					out.WriteHeader(http.StatusRequestEntityTooLarge)
				case "c":
					out.WriteHeader(test.partStatus)
				case notice:
					if test.noticeCode == 0 {
						t.Error("unclassified rejection sent a notice")
						out.WriteHeader(http.StatusForbidden)
						return
					}
					out.WriteHeader(test.noticeCode)
					_ = json.NewEncoder(out).Encode(test.noticeReply)
				case "ab", "next":
					_ = json.NewEncoder(out).Encode(post{ID: "confirmed"})
				default:
					t.Errorf("unexpected message: %q", p.Message)
					out.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{}),
				config: credentials.MattermostConfig{PublicURL: "https://pandbox.example"}}
			source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped}, wake: make(chan struct{})}
			source.publish(1, "abcd")
			source.publish(2, "next")
			store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
			sender := testEventSender(w, "channel")
			sender.postLimit = 1024
			replay := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: &sender}
			err := replay.Run(t.Context(), store.cursor)
			want := []string{"abcd", "ab", "cd", "c"}
			if test.noticeCode != 0 {
				want = append(want, notice)
			}
			if test.outcome == delivery.Delivered {
				if err != nil || store.cursor.Seq != 2 {
					t.Fatalf("checkpoint=%+v, error=%v", store.cursor, err)
				}
				want = append(want, "next")
				freshSender := testEventSender(w, "channel")
				replay.Sink = &freshSender
				if err := replay.Run(t.Context(), store.cursor); err != nil {
					t.Fatal(err)
				}
			} else {
				var blocked *delivery.Blocked
				if !errors.As(err, &blocked) || blocked.Outcome != test.outcome || !blocked.PartiallyDelivered || store.cursor.Seq != 0 {
					t.Fatalf("checkpoint=%+v, error=%v", store.cursor, err)
				}
			}
			var got []string
			for len(writes) > 0 {
				p := <-writes
				if p.ChannelID != "channel" || p.PendingPostID == "" {
					t.Fatalf("invalid API write: %+v", p)
				}
				got = append(got, p.Message)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("writes=%q, want %q", got, want)
			}
		})
	}
}

func activeOutputContext(ctx context.Context) error { return ctx.Err() }

func testEventSender(w *worker, channelID string) eventSender {
	return eventSender{worker: w, channelID: channelID, postLimit: 16383, pacer: delivery.NewPacer(0, nil),
		checkLink: activeOutputContext, checkFileRoom: activeOutputContext, checkFileLink: activeOutputContext}
}

func TestMattermostSenderRequiresAuthorizationAndPacing(t *testing.T) {
	for _, sender := range []*eventSender{{pacer: delivery.NewPacer(0, nil)}, {checkLink: activeOutputContext}} {
		err := sender.write(t.Context(), func(context.Context) error {
			t.Error("sender without authorization or pacing tried to write")
			return nil
		})
		if !errors.Is(err, errOutputSenderUnconfigured) {
			t.Fatalf("unconfigured sender returned %v", err)
		}
	}
}

func TestMattermostPostLimitCannotFitRoleLabel(t *testing.T) {
	sender := testEventSender(&worker{}, "channel")
	sender.postLimit = 1
	room := conversation.Conversation{Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}}}
	result := sender.SendEvent(t.Context(), room, conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary,
		Data: map[string]any{"text": "unpublishable with its role label"}})
	if result.Outcome != delivery.Refused || !result.Permanent {
		t.Fatalf("unsplittable post returned %+v", result)
	}
}

func TestToolCardsAreScopedToTheInvocation(t *testing.T) {
	type written struct {
		path string
		post post
	}
	writes := make(chan written, 10)
	nextID := 0
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Error("missing post body")
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		writes <- written{path: req.URL.Path, post: p}
		nextID++
		p.ID = fmt.Sprintf("card-%d", nextID)
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	current := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
	event := func(role conversation.Role, generation int, execution, turn, phase string) conversation.Event {
		return conversation.Event{Type: conversation.EventAgentTool, Role: role, Generation: generation, ExecutionID: execution, TurnID: turn, Full: true,
			Data: map[string]any{"phase": phase, "tool_id": "same-tool", "name": "Read", "arguments_json": "private raw arguments", "result_json": "private raw result"}}
	}
	sender := testEventSender(w, "channel")
	sender.setAnchor(conversation.Primary, "primary-root")
	sender.setAnchor(conversation.Peer, "peer-root")
	steps := []struct {
		event conversation.Event
		path  string
	}{
		{event(conversation.Primary, 1, "exec-a", "turn", "started"), "/api/v4/posts"},
		{event(conversation.Peer, 1, "exec-a", "turn", "started"), "/api/v4/posts"},
		{event(conversation.Primary, 2, "exec-b", "turn", "started"), "/api/v4/posts"},
		{event(conversation.Peer, 1, "exec-a", "turn", "completed"), "/api/v4/posts/card-2/patch"},
		{event(conversation.Primary, 1, "exec-a", "turn", "completed"), "/api/v4/posts/card-1/patch"},
		{event(conversation.Primary, 2, "exec-b", "turn", "completed"), "/api/v4/posts/card-3/patch"},
		{event(conversation.Primary, 2, "exec-b", "", "completed"), "/api/v4/posts"},
	}
	toolAuthor := map[conversation.Role]string{conversation.Primary: "Primary · Codex", conversation.Peer: "Peer · Claude Code"}
	for _, step := range steps {
		if result := sender.send(t.Context(), current, step.event); len(result) != 1 || !result.settled() {
			t.Fatalf("tool event delivery: %+v", result)
		}
		got := inboundReceive(t, writes)
		payload, _ := json.Marshal(got.post.Props["attachments"])
		if got.path != step.path || got.post.Message != "" ||
			got.post.Props["override_username"] != toolAuthor[step.event.Role] || strings.Contains(string(payload), "private raw") ||
			strings.Contains(string(payload), `"Input"`) || strings.Contains(string(payload), `"Output"`) {
			t.Fatalf("unexpected tool delivery: %+v (%s)", got, payload)
		}
	}
	newReader := testEventSender(w, "channel")
	newReader.setAnchor(conversation.Primary, "new-primary-root")
	if result := newReader.send(t.Context(), current, event(conversation.Primary, 2, "exec-b", "turn", "completed")); !result.settled() {
		t.Fatalf("standalone completion: %+v", result)
	}
	if got := inboundReceive(t, writes); got.path != "/api/v4/posts" {
		t.Fatalf("new reader tried to edit an old card: %+v", got)
	}
	long := event(conversation.Primary, 2, "exec-b", "turn", "completed")
	long.Data["output"] = strings.Repeat("x", 5000) + "beyond short view"
	if result := newReader.send(t.Context(), current, long); !result.settled() {
		t.Fatalf("long completion: %+v", result)
	}
	payload, _ := json.Marshal(inboundReceive(t, writes).post.Props["attachments"])
	if !strings.Contains(string(payload), "beyond short view") {
		t.Fatal("the tool card lost output that fits the server budget")
	}
}

func TestTurnAndCompactionUseOnlyReportedValues(t *testing.T) {
	posts := make(chan post, 2)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("unexpected card request: %s", req.URL.Path)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		posts <- p
		p.ID = "confirmed"
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	cardFrom := func(event conversation.Event) outputCard {
		t.Helper()
		event.Role = conversation.Primary
		if result := sender.send(t.Context(), conversation.Conversation{}, event); len(result) != 1 || !result.settled() {
			t.Fatalf("card delivery: %+v", result)
		}
		p := inboundReceive(t, posts)
		blob, _ := json.Marshal(p.Props["attachments"])
		var cards []outputCard
		var wantAuthor any
		if event.Agent == "codex" {
			wantAuthor = "Codex"
		}
		if json.Unmarshal(blob, &cards) != nil || len(cards) != 1 || p.Message != "" || p.Props["override_username"] != wantAuthor {
			t.Fatalf("wrong card for a solo room: %+v", p)
		}
		return cards[0]
	}
	summary := cardFrom(conversation.Event{Type: conversation.EventAgentTurn, Agent: "codex", Full: true, Data: map[string]any{
		"phase": "completed", "status": "completed", "duration_ms": int64(1234), "model": "gpt-6.2-sol", "effort": "low",
		"usage": bson.D{{Key: "input_tokens", Value: int64(0)}}, "usage_incomplete": bson.A{"output_tokens"},
	}})
	compact := cardFrom(conversation.Event{Type: conversation.EventAgentCompact, Data: map[string]any{"trigger": "auto", "before_tokens": int32(128), "after_tokens": int64(0)}})
	if summary.Title != "Done" || compact.Title != "Context compacted" {
		t.Fatalf("summary or compaction title missing: %+v %+v", summary, compact)
	}
	fields := func(card outputCard) map[string]string {
		result := make(map[string]string)
		for _, field := range card.Fields {
			result[field.Title] = field.Value
		}
		return result
	}
	if got := fields(summary); got["Execution time"] != "1.2s" || got["Model"] != "GPT-6.2 Sol" || got["Effort"] != "Low" ||
		got["Input Total"] != "0" || got["Output Total"] != "unknown" || got["Cached Total"] != "" {
		t.Fatalf("unexpected turn fields: %v", got)
	}
	if got := fields(compact); got["Trigger"] != "auto" || !strings.HasSuffix(compact.Text, "Before: 128. After: 0.") || len(got) != 1 {
		t.Fatalf("unexpected compaction fields: %v", got)
	}
}

func TestToolCompletionAfterEditWindow(t *testing.T) {
	const edit = "/api/v4/posts/tool-card/patch"
	const get = "/api/v4/posts/tool-card"
	const create = "/api/v4/posts"
	const completed = "short result"
	cases := []struct {
		name   string
		writes []toolEditWrite
		cursor uint64
	}{
		{"edit window expired", []toolEditWrite{
			{edit, completed, http.StatusBadRequest},
			{create, completed, http.StatusCreated},
			{create, "The next agent reply", http.StatusCreated},
		}, 3},
		{"400 after uncertain edit", []toolEditWrite{
			{edit, completed, http.StatusBadGateway},
			{edit, completed, http.StatusBadRequest},
		}, 1},
		{"standalone creation refused", []toolEditWrite{
			{edit, completed, http.StatusBadRequest},
			{create, completed, http.StatusForbidden},
		}, 1},
		{"edit too large", []toolEditWrite{
			{edit, completed, http.StatusRequestEntityTooLarge},
		}, 1},
		{"413 after uncertain edit", []toolEditWrite{
			{edit, completed, http.StatusBadGateway},
			{edit, completed, http.StatusRequestEntityTooLarge},
		}, 1},
		{"edit access denied", []toolEditWrite{
			{edit, completed, http.StatusForbidden},
			{get, "", http.StatusForbidden},
		}, 1},
		{"deleted tool start", []toolEditWrite{
			{edit, completed, http.StatusForbidden},
			{get, "", http.StatusNotFound},
			{create, completed, http.StatusCreated},
			{create, "The next agent reply", http.StatusCreated},
		}, 3},
		{"403 after uncertain edit", []toolEditWrite{
			{edit, completed, http.StatusBadGateway},
			{edit, completed, http.StatusForbidden},
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, withVirtualTime(func(t *testing.T) {
			writes := append([]toolEditWrite{{create, "Working…", http.StatusCreated}, {create, "🔧 Read", http.StatusCreated}}, tc.writes...)
			checkToolCompletionFallback(t, writes, tc.cursor)
		}))
	}
}

func checkToolCompletionFallback(t *testing.T, writes []toolEditWrite, wantCursor uint64) {
	t.Helper()
	server, expected := toolEditTestServer(t, writes)
	input := make(chan conversation.SendRequest, 1)
	links := &replayLinkStore{link: Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"},
		cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
	service := New(Dependencies{Links: links, Conversations: inboundConversations{input: input}})
	w := connectMembershipTestServer(t, service, server)
	r := w.room("room")
	current := conversation.Conversation{ID: "room-conversation", Status: conversation.StatusStopped, EventSeq: 3, Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
	r.output.Reader = &roomReader{Context: w.ctx, Generation: links.cursor.Generation, Done: make(chan struct{})}
	sender := &eventSender{worker: w, channelID: r.id, postLimit: 1024, pacer: w.outputPacer, checkLink: activeOutputContext}
	replay := delivery.Reader{ConversationID: current.ID, Source: &restartConversations{current: current, events: toolEditTestEvents()},
		Checkpoints: roomCheckpoints{store: links, link: links.link}, Sink: sender}
	err := replay.Run(t.Context(), links.cursor)
	after, complete := links.cursor.Seq, err == nil
	wantComplete := wantCursor == 3
	if after != wantCursor || complete != wantComplete || len(expected) != 0 {
		t.Fatalf("cursor=%d, complete=%t, remaining writes=%d", after, complete, len(expected))
	}
	if wantComplete && len(sender.toolPosts) != 0 {
		t.Fatal("standalone completion retained the expired card binding")
	}
	w.onPost(r, post{ID: "owner-post", ChannelID: r.id, UserID: "new-owner", Message: "Next owner post"})
	if got := inboundReceive(t, input); got.ConversationID != current.ID || got.Text != "Next owner post" {
		t.Fatalf("next owner post = %+v", got)
	}
}

func toolEditTestEvents() []conversation.Event {
	tool := conversation.Event{Seq: 1, Type: conversation.EventAgentTool, Role: conversation.Peer,
		Agent: "claude", TurnID: "turn", ExecutionID: "exec", Generation: 1, Full: true,
		Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Read"}}
	completed := tool
	completed.Seq = 2
	completed.Data = map[string]any{"phase": "completed", "tool_id": "tool", "name": "Read",
		"output": "short result", "result_json": "private raw result"}
	return []conversation.Event{tool, completed, {Seq: 3, Type: conversation.EventAgentText, Role: conversation.Peer,
		Data: map[string]any{"text": "The next agent reply"}}}
}

type toolEditWrite struct {
	path, contains string
	status         int
}

func toolEditTestServer(t *testing.T, writes []toolEditWrite) (*httptest.Server, <-chan toolEditWrite) {
	t.Helper()
	expected := make(chan toolEditWrite, len(writes))
	for _, write := range writes {
		expected <- write
	}
	server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/room":
			_ = reply.Encode(channel{ID: "room", Type: "P"})
		case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner", "/api/v4/posts/controls/patch":
		case "/api/v4/posts/owner-post":
			_ = reply.Encode(post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "Next owner post"})
		case "/api/v4/posts/tool-card":
			if req.Method != http.MethodGet {
				t.Errorf("unexpected tool lookup: %s", req.Method)
			}
			assertToolEditWrite(t, out, req, post{}, expected)
		case "/api/v4/posts", "/api/v4/posts/tool-card/patch":
			var p post
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Errorf("invalid post %s: %v", req.URL.Path, err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
			if p.Message == "Pandbox" || strings.Contains(p.Message, "Your post was not sent to the agent because chat output is paused") {
				_ = reply.Encode(post{ID: "controls"})
				return
			}
			assertToolEditWrite(t, out, req, p, expected)
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	t.Cleanup(server.Close)
	return server, expected
}

func assertToolEditWrite(t *testing.T, out http.ResponseWriter, req *http.Request, p post, expected <-chan toolEditWrite) {
	t.Helper()
	select {
	case want := <-expected:
		payload, _ := json.Marshal(p.Props["attachments"])
		if req.URL.Path != want.path || !strings.Contains(p.Message+string(payload), want.contains) {
			t.Errorf("write %s %q %s, want %s containing %q", req.URL.Path, p.Message, payload, want.path, want.contains)
		}
		if want.contains == "🔧 Read" || want.contains == "short result" {
			if p.Message != "" || p.Props["override_username"] != "Peer · Claude Code" ||
				strings.Contains(string(payload), "private raw") ||
				!strings.Contains(string(payload), "🔧 Read") {
				t.Errorf("invalid card identity or contents: %+v", p)
			}
			if req.Method == http.MethodPost && p.PendingPostID == "" {
				t.Error("card creation did not use a pending post ID")
			}
			if req.Method == http.MethodPost && p.RootID != "working-root" {
				t.Errorf("tool post went outside the start thread: %+v", p)
			}
		}
		out.WriteHeader(want.status)
		if want.status == http.StatusBadRequest {
			_ = json.NewEncoder(out).Encode(map[string]any{"id": "api.post.update_post.permissions_time_limit.app_error",
				"message": "You cannot edit a post after the time limit.", "status_code": http.StatusBadRequest})
		} else if want.status == http.StatusNotFound && req.Method == http.MethodGet {
			_ = json.NewEncoder(out).Encode(map[string]string{"id": missingPostError})
		} else if want.status == http.StatusForbidden && req.Method == http.MethodPut {
			_ = json.NewEncoder(out).Encode(map[string]string{"id": "api.context.permissions.app_error"})
		} else if want.status == http.StatusCreated {
			p.ID = "tool-card"
			if want.contains == "Working…" {
				p.ID = "working-root"
			}
			_ = json.NewEncoder(out).Encode(p)
		}
	default:
		t.Errorf("unexpected write %s: %+v", req.URL.Path, p)
		out.WriteHeader(http.StatusForbidden)
	}
}

type roomNameTestSandbox struct{}

func (roomNameTestSandbox) Get(_ context.Context, owner, id string) (session.Record, error) {
	if owner != "owner" || id != "sandbox-id" {
		return session.Record{}, session.ErrNotFound
	}
	return session.Record{DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}, nil
}

func TestMattermostDeliveryNoticesUseTheRegularPostSender(t *testing.T) {
	posts := make(chan post, 2)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(out, req)
			return
		}
		posts <- p
		_ = json.NewEncoder(out).Encode(post{ID: "confirmed"})
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), owner: "owner",
		service: New(Dependencies{Sandboxes: roomNameTestSandbox{}}),
		config:  credentials.MattermostConfig{PublicURL: "https://pandbox.example"}}
	sender := testEventSender(w, "channel")
	room := conversation.Conversation{ID: "room-id", SessionID: "sandbox-id"}
	retention := sender.SendGap(t.Context(), room, delivery.Gap{From: 2, Through: 5})
	room.SessionID = "missing-sandbox-id"
	single := sender.SendGap(t.Context(), room, delivery.Gap{From: 6, Through: 6})
	if retention.Outcome != delivery.Delivered || single.Outcome != delivery.Delivered {
		t.Fatalf("notices not confirmed: %+v, %+v", retention, single)
	}
	for _, want := range []string{
		"Pandbox’s retained history no longer includes conversation events 2–5. Open Pandbox to check himalia.",
		"Pandbox’s retained history no longer includes conversation event 6. Open Pandbox to check this room.",
	} {
		p := inboundReceive(t, posts)
		if p.PendingPostID == "" || p.ChannelID != "channel" || p.Message != want+"\n"+w.config.PublicURL {
			t.Fatalf("unexpected gap notice: %+v", p)
		}
	}
}

func TestMattermostRefusedGapNoticeIsNotSkippable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
		out.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	t.Cleanup(server.Close)
	sender := testEventSender(&worker{client: newClient(server.URL, "bot"), service: New(Dependencies{})}, "channel")
	result := sender.SendGap(t.Context(), conversation.Conversation{ID: "room"}, delivery.Gap{From: 2, Through: 4})
	if result.Outcome != delivery.Refused || result.Permanent {
		t.Fatalf("failed retention gap notice returned %+v", result)
	}
}

func TestMattermostRawGapEndsThinkingButKeepsTheThread(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	room := noticePair()
	role := conversation.Primary
	event := conversation.Event{Type: conversation.EventAgentOutputGap, Role: role, Generation: 1}
	thinking := conversation.Event{Type: conversation.EventAgentReasoning, Role: role, TurnID: "turn", Generation: 1}.AnchorEvent()
	check := func(step string) {
		t.Helper()
		if run, anchor := sender.placement.ThinkingAnchor(thinking), sender.placement.Anchor(role); run != "" || anchor != "primary-anchor" {
			t.Fatalf("%s gap produced run=%q, anchor=%q", step, run, anchor)
		}
	}
	sender.placement.SetThinkingAnchor(thinking, "primary-anchor")
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), room, event), "", "")
	check("rendering")
	sender.placement.SetThinkingAnchor(thinking, "primary-anchor")
	sender.settleSkippedThreadEvent(room, event)
	check("skipping")
}
