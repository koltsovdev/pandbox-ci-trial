package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAgentPostsUseCurrentIconVersionAndKeepItDuringRetry(t *testing.T) {
	const base = "https://pandbox.example"
	posts := make(chan post, 8)
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent post
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("decode post: %v", err)
			return
		}
		attempts++
		posts <- sent
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		sent.ID = "saved"
		_ = json.NewEncoder(w).Encode(sent)
	}))
	defer server.Close()
	versions := map[string]string{"claude": "first", "codex": "codex"}
	reads := 0
	service := New(Dependencies{IconVersion: func(owner, kind string) string {
		if owner != "owner" {
			t.Error("icon lookup used the wrong owner")
		}
		reads++
		return versions[kind]
	}})
	w := &worker{service: service, owner: "owner", ctx: t.Context(), config: credentials.MattermostConfig{PublicURL: base}, client: newClient(server.URL, "token")}
	sender := testEventSender(w, "channel")
	sender.postLimit = 1024
	send := func(agent string) post {
		t.Helper()
		result := sender.send(t.Context(), conversation.Conversation{}, conversation.Event{
			Type: conversation.EventAgentText, Role: conversation.Primary, Agent: agent, Data: map[string]any{"text": "An answer"},
		})
		if !result.settled() {
			t.Fatalf("send %s = %+v", agent, result)
		}
		return inboundReceive(t, posts)
	}
	first := send("claude")
	retry := inboundReceive(t, posts)
	if first.PendingPostID != retry.PendingPostID || reads != 1 ||
		first.Props["override_icon_url"] != base+"/agent-icons/claude.png?v=first" ||
		retry.Props["override_icon_url"] != first.Props["override_icon_url"] {
		t.Fatal("retry did not preserve the original icon URL")
	}
	if got := send("codex").Props["override_icon_url"]; got != base+"/agent-icons/codex.png?v=codex" {
		t.Fatalf("Codex URL = %v", got)
	}
	versions["claude"] = "replacement"
	if got := send("claude").Props["override_icon_url"]; got != base+"/agent-icons/claude.png?v=replacement" {
		t.Fatalf("replacement Claude URL = %v", got)
	}
	versions["claude"] = "bundled"
	if got := send("claude").Props["override_icon_url"]; got != base+"/agent-icons/claude.png?v=bundled" {
		t.Fatalf("reset Claude URL = %v", got)
	}
	delete(versions, "claude")
	if got := send("claude").Props["override_icon_url"]; got != base+"/agent-icons/claude.png" {
		t.Fatalf("unversioned fallback URL = %v", got)
	}
}

func TestToolCardKeepsItsIconWhenEdited(t *testing.T) {
	const base = "https://pandbox.example"
	writes := make(chan toolFixtureWrite, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent post
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("decode post: %v", err)
			return
		}
		sent.ID = "tool-card"
		writes <- toolFixtureWrite{post: sent, method: r.Method, path: r.URL.Path}
		_ = json.NewEncoder(w).Encode(sent)
	}))
	defer server.Close()
	version := "original"
	reads := 0
	service := New(Dependencies{IconVersion: func(string, string) string {
		reads++
		return version
	}})
	w := &worker{service: service, ctx: t.Context(), config: credentials.MattermostConfig{PublicURL: base}, client: newClient(server.URL, "token")}
	sender := testEventSender(w, "channel")
	clockCtx, cancelClock := context.WithCancel(t.Context())
	sender.toolClockCtx = clockCtx
	defer func() {
		cancelClock()
		sender.toolClocks.Wait()
	}()
	sender.setAnchor(conversation.Peer, "working-post")
	room := conversation.Conversation{Status: conversation.StatusActive}
	events := toolEditTestEvents()
	started := time.Now()
	events[0].Data["started_at"] = started
	if got := sender.send(t.Context(), room, events[0]); !got.settled() {
		t.Fatalf("create: %+v", got)
	}
	original := inboundReceive(t, writes)
	if original.Message != "" || original.Props["override_icon_url"] != base+"/agent-icons/claude.png?v=original" {
		t.Fatalf("start card author = %+v", original)
	}
	version = "replacement"
	keys := sender.toolPostKeys(conversation.Peer)
	if len(keys) != 1 {
		t.Fatalf("expected one tool binding, got %d", len(keys))
	}
	sender.paintToolClock(sender.toolPosts[keys[0]], started.Add(5*time.Second))
	checkToolCardUpdate(t, inboundReceive(t, writes), original, cardInfo, "in progress · 0:05")
	if got := sender.send(t.Context(), room, events[1]); !got.settled() {
		t.Fatalf("edit: %+v", got)
	}
	checkToolCardUpdate(t, inboundReceive(t, writes), original, cardSuccess, "duration unknown")
	if reads != 1 {
		t.Fatalf("expected one icon lookup, got %d", reads)
	}
}

func TestAgentPostIdentityChecksReturnedProps(t *testing.T) {
	const public = "https://pandbox.example/pandbox"
	solo := conversation.Conversation{Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}},
	}}
	for _, test := range []struct {
		name    string
		flags   identityFlags
		initial IdentitySupport
		result  IdentitySupport
		refuse  bool
	}{
		{name: "server keeps overrides", flags: identityFlags{"true", "true"}, initial: identityUnchecked, result: identitySupported},
		{name: "missing flags", flags: identityFlags{username: "true"}, initial: identityUnchecked, result: identityUnchecked},
		{name: "disabled username", flags: identityFlags{"false", "true"}, initial: identityUnsupported, result: identityUnsupported},
		{name: "disabled icon", flags: identityFlags{icon: "false"}, initial: identityUnsupported, result: identityUnsupported},
		{name: "refused post", flags: identityFlags{"true", "true"}, initial: identityUnchecked, result: identityUnchecked, refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			posts := make(chan post, 2)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
				var sent post
				if request.Method != http.MethodPost || request.URL.Path != "/api/v4/posts" || json.NewDecoder(request.Body).Decode(&sent) != nil {
					t.Error("expected an agent post")
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				posts <- sent
				if test.refuse && sent.PendingPostID != "" {
					out.WriteHeader(http.StatusForbidden)
					return
				}
				sent.ID = "published-post"
				_ = json.NewEncoder(out).Encode(sent)
			}))
			defer server.Close()
			config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: public, BotID: "bot"}
			service := New(Dependencies{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			worker := &worker{service: service, ctx: t.Context(), client: newClient(server.URL, "token"), config: config}
			service.worker = worker
			worker.recordIdentityFlags(test.flags)
			if got := service.identitySupport(config); got != test.initial {
				t.Fatalf("before any post: %q, want %q", got, test.initial)
			}
			sender := testEventSender(worker, "channel")
			sender.postLimit = 1024
			result := sender.postAnswer(t.Context(), worker.answerIdentity(solo, conversation.Event{Role: conversation.Primary}), "The answer", nil)
			if result.settled() == test.refuse {
				t.Fatalf("post result = %+v", result)
			}
			sent := inboundReceive(t, posts)
			wantMessage := "The answer"
			if test.initial == identityUnsupported {
				wantMessage = "**Claude Code · Opus 5.5**\n\n" + wantMessage
			}
			if sent.Message != wantMessage || sent.PendingPostID == "" {
				t.Fatalf("wrong Automatic author treatment: %+v", sent)
			}
			if test.initial == identityUnsupported {
				if len(sent.Props) != 0 {
					t.Fatalf("posted an override after the server refused it: %+v", sent)
				}
			} else if len(sent.Props) != 3 || sent.Props["from_webhook"] != "true" ||
				sent.Props["override_username"] != "Claude Code · Opus 5.5" ||
				sent.Props["override_icon_url"] != public+"/agent-icons/claude.png" {
				t.Fatalf("wrong agent override: %+v", sent)
			}
			if got := service.identitySupport(config); got != test.result {
				t.Fatalf("after the post: %q, want %q", got, test.result)
			}
		})
	}
}

func TestAgentPostUsesTheEventsAuthorSelection(t *testing.T) {
	current := conversation.Conversation{Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "max"}},
	}}
	event := conversation.Event{Role: conversation.Primary, Agent: "codex", Type: conversation.EventAgentText, Full: true,
		Data: map[string]any{"author_selection": bson.D{{Key: "model", Value: "gpt-6.1-sol"}, {Key: "effort", Value: "low"}}}}
	w := &worker{}
	if got := w.answerIdentity(current, event).props["override_username"]; got != "Codex · GPT-6.1 Sol" {
		t.Fatalf("agent’s event was displayed with the wrong selection: %v", got)
	}
	event.Data["author_selection"] = bson.D{}
	if got := w.answerIdentity(current, event).props["override_username"]; got != "Codex" {
		t.Fatalf("unknown selection was taken from a different generation: %v", got)
	}
}

func TestIdentityObservationCannotCrossWorkerReplacement(t *testing.T) {
	heard := 0
	service := New(Dependencies{SettingsChanged: func() { heard++ }})
	config := credentials.MattermostConfig{ServerURL: "https://chat.example", BotID: "bot", BotToken: "old-token"}
	current := &worker{service: service, config: config, ctx: t.Context()}
	service.worker = current
	current.recordIdentityFlags(identityFlags{"true", "true"})
	identity := post{Props: map[string]any{"from_webhook": "true", "override_username": "Agent", "override_icon_url": "https://pandbox.example/icon.png"}}
	current.observeIdentity(identity, identity)
	if got := service.identitySupport(config); got != identitySupported {
		t.Fatalf("first worker status = %q", got)
	}
	current.observeIdentity(identity, identity)
	if heard != 1 {
		t.Fatalf("one changed status was told %d times", heard)
	}
	service.worker = &worker{service: service, config: config, ctx: t.Context()}
	current.observeIdentity(identity, post{})
	if got := service.identitySupport(config); got != identityUnchecked {
		t.Fatalf("replacement inherited the old worker status: %q", got)
	}
	if heard != 1 {
		t.Fatal("a replaced worker told of its status")
	}
}

func TestMattermostRepairsTheFirstStrippedVerifiedOverrideOnItsExactPost(t *testing.T) {
	for _, scenario := range []string{"ack", "lost patch ack", "edit window expired", "missing post"} {
		t.Run(scenario, func(t *testing.T) {
			const channel, bot = "channel", "bot"
			const label = "Primary · Claude Code · Opus 5.5"
			const line = "**" + label + "**\n\n"
			var mu sync.Mutex
			creates, patches := 0, 0
			stored := make(map[string]post)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.Method {
				case http.MethodPost:
					var p post
					if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					creates++
					p.ID, p.UserID = strconv.Itoa(creates), bot
					switch creates {
					case 1:
						if p.Message != "first" || p.Props["override_username"] != label {
							t.Errorf("unknown support: %+v", p)
						}
					case 2:
						if p.Message != "second" || p.Props["override_username"] != label {
							t.Errorf("verified support: %+v", p)
						}
						p.Props = withoutIdentityOverride(p.Props)
					case 3:
						if p.Message != line+"third" || p.Props["override_username"] != nil {
							t.Errorf("unsupported: %+v", p)
						}
					}
					stored[p.ID] = p
					_ = json.NewEncoder(w).Encode(p)
				case http.MethodGet:
					if r.URL.Path != "/api/v4/posts/2" {
						t.Errorf("wrong repair read: %s", r.URL.Path)
					}
					if scenario == "missing post" {
						w.WriteHeader(http.StatusNotFound)
						_ = json.NewEncoder(w).Encode(map[string]string{"id": missingPostError})
						return
					}
					_ = json.NewEncoder(w).Encode(stored["2"])
				case http.MethodPut:
					var update post
					p := stored["2"]
					if r.URL.Path != "/api/v4/posts/2/patch" || json.NewDecoder(r.Body).Decode(&update) != nil ||
						update.Message != line+"second" ||
						update.Props[deliveryMarkerProp] == nil || update.Props[deliveryMarkerProp] != p.Props[deliveryMarkerProp] ||
						update.Props[threadRoleProp] != "primary" || update.Props[threadGenerationProp] != "generation" {
						t.Errorf("unsafe same-post repair: %s %+v", r.URL.Path, update)
					}
					patches++
					if scenario == "edit window expired" {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]string{"id": postEditTimeLimitError})
						return
					}
					p.Message, p.Props = update.Message, update.Props
					stored["2"] = p
					if scenario == "lost patch ack" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					_ = json.NewEncoder(w).Encode(p)
				default:
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()

			service := New(Dependencies{})
			config := credentials.MattermostConfig{PublicURL: "https://pandbox.example", BotID: bot}
			w := &worker{service: service, ctx: t.Context(), client: newClient(server.URL, "token"), config: config}
			service.worker = w
			w.recordIdentityFlags(identityFlags{"true", "true"})
			sender := testEventSender(w, channel)
			sender.postLimit, sender.generation = 1024, "generation"
			room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
				{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}},
				{Role: conversation.Peer},
			}}
			sink := replaySink{eventSender: &sender, key: deliveryWriteKey{
				link: Link{ChannelID: channel, ConversationID: room.ID}, generation: sender.generation, botID: bot,
			}, writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt)}}
			for i, body := range []string{"first", "second", "third"} {
				seq := uint64(i + 1)
				event := conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary, Seq: seq, Data: map[string]any{"text": body}}
				ctx := sink.scoped(t.Context(), seq, "event")
				result := sender.SendEvent(ctx, room, event)
				if scenario == "lost patch ack" && seq == 2 {
					if result.Outcome != delivery.Unconfirmed {
						t.Fatalf("lost edit acknowledgement allowed the cursor to advance: %+v", result)
					}
					result = sender.SendEvent(ctx, room, event)
				}
				if result.Outcome != delivery.Delivered {
					t.Fatalf("event %d = %+v", seq, result)
				}
				if seq == 2 {
					for _, receipt := range sink.writes.receipts {
						if receipt.confirmed.ID != "2" {
							t.Fatalf("stripped post lost its confirmed receipt: %+v", receipt)
						}
					}
				}
				sink.writes.settledThrough(seq)
			}
			mu.Lock()
			defer mu.Unlock()
			wantPatches, wantBody := 1, line+"second"
			if scenario == "missing post" || scenario == "edit window expired" {
				wantBody = "second"
				if scenario == "missing post" {
					wantPatches = 0
				}
			}
			if creates != 3 || patches != wantPatches || stored["2"].Message != wantBody || stored["3"].Message != line+"third" {
				t.Fatalf("duplicate or missing repair: creates=%d patches=%d post=%+v", creates, patches, stored["2"])
			}
		})
	}
}

func TestMattermostRepairsFirstWorkingPostWhenServerStripsIdentity(t *testing.T) {
	const label = "Primary · Codex"
	const repaired = "**" + label + "**\n\nWorking…"
	for _, tc := range []struct {
		name       string
		editStatus int
		working    string
	}{
		{"repair accepted", http.StatusOK, repaired},
		{"repair forbidden", http.StatusForbidden, "Working…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := Link{ChannelID: "channel", ConversationID: "room"}
			const bot, generation = "bot", "generation"
			const privateDetail = "private Mattermost error detail"
			var working post
			var mu sync.Mutex
			var created []post
			var edits int
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case req.Method == http.MethodPost && req.URL.Path == "/api/v4/posts":
					var sent post
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
						t.Error(err)
						out.WriteHeader(http.StatusBadRequest)
						return
					}
					sent.ID, sent.UserID = strconv.Itoa(len(created)+1), bot
					created = append(created, sent)
					if len(created) == 1 {
						working = sent
						working.Props = withoutIdentityOverride(sent.Props)
						sent = working
					}
					_ = json.NewEncoder(out).Encode(sent)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v4/posts/1":
					_ = json.NewEncoder(out).Encode(working)
				case req.Method == http.MethodPut && req.URL.Path == "/api/v4/posts/1/patch":
					var update post
					if err := json.NewDecoder(req.Body).Decode(&update); err != nil || update.Message != repaired ||
						update.Props[threadRoleProp] != "primary" || update.Props["override_username"] != nil ||
						update.Props[deliveryMarkerProp] == nil || update.Props[deliveryMarkerProp] != working.Props[deliveryMarkerProp] {
						t.Errorf("wrong Working post repair: %+v (%v)", update, err)
					}
					edits++
					if tc.editStatus == http.StatusForbidden {
						out.WriteHeader(tc.editStatus)
						_ = json.NewEncoder(out).Encode(map[string]string{"message": privateDetail})
						return
					}
					working.Message, working.Props = update.Message, update.Props
					_ = json.NewEncoder(out).Encode(working)
				default:
					t.Errorf("unexpected Working post request: %s %s", req.Method, req.URL.Path)
					http.NotFound(out, req)
				}
			}))
			defer server.Close()

			var logs bytes.Buffer
			service := New(Dependencies{Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
			config := credentials.MattermostConfig{PublicURL: "https://pandbox.example", BotID: bot}
			w := &worker{ctx: t.Context(), service: service, config: config, client: newClient(server.URL, "token")}
			service.worker = w
			w.recordIdentityFlags(identityFlags{"true", "true"})
			sender := testEventSender(w, link.ChannelID)
			sender.generation = generation
			sink := replaySink{eventSender: &sender, key: deliveryWriteKey{link: link, generation: generation, botID: bot},
				writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt), threadRoots: make(map[deliveryWriteKey]replayThread)}}
			room := noticePair()
			room.Status, room.EventSeq = conversation.StatusStopped, 2
			source := &restartConversations{current: room, events: []conversation.Event{
				{Seq: 1, Type: conversation.EventMessageRefused, Role: conversation.Primary, Agent: "codex",
					Data: map[string]any{"from": "primary", "to": "peer", "code": "queue_full", "reason": "The inbox is full."}},
				{Seq: 2, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "Next answer"}},
			}}
			links := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Seeded: true, Generation: generation}}
			reader := delivery.Reader{ConversationID: room.ID, Source: source, Checkpoints: roomCheckpoints{store: links, link: link}, Sink: sink}
			if err := reader.Run(t.Context(), links.cursor); err != nil || links.cursor.Seq != room.EventSeq {
				t.Fatalf("Working post stalled output at checkpoint %d: %v", links.cursor.Seq, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if edits != 1 || len(created) != 3 || working.Message != tc.working ||
				created[0].Message != "Working…" || created[0].Props["override_username"] != label ||
				created[0].Props["override_icon_url"] == nil || created[1].RootID != working.ID ||
				created[1].Message != "Message to Claude refused: The inbox is full." ||
				created[2].Message != "**"+label+"**\n\nNext answer" || created[2].Props["override_username"] != nil ||
				service.identitySupport(config) != identityUnsupported {
				t.Fatalf("wrong output after author repair: edits=%d, Working=%+v, posts=%+v", edits, working, created)
			}
			if tc.editStatus == http.StatusForbidden {
				var warning struct {
					Level      string
					HTTPStatus int `json:"http_status"`
				}
				if err := json.Unmarshal(logs.Bytes(), &warning); err != nil || warning.Level != "WARN" ||
					warning.HTTPStatus != tc.editStatus || strings.Contains(logs.String(), privateDetail) {
					t.Fatalf("missing or unsafe repair warning: %s", logs.String())
				}
			}
		})
	}
}

func TestMattermostExplicitAuthorModesNeverTryOverride(t *testing.T) {
	w := &worker{}
	current := conversation.Conversation{Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}}}}
	event := conversation.Event{Role: conversation.Primary}
	for _, tc := range []struct {
		mode installation.ChatAuthorDisplay
		want string
	}{
		{installation.ChatAuthorLine, "**Claude Code · Opus 5.5**\n\n"},
		{installation.ChatAuthorBot, ""},
	} {
		w.presentation.Store(&installation.ChatPresentation{AuthorDisplay: tc.mode})
		got := w.answerIdentity(current, event)
		if got.prefix != tc.want || got.fallback != "" || len(got.props) != 0 {
			t.Fatalf("%s: %+v", tc.mode, got)
		}
	}
}

func TestMattermostRepairsBylineOnlyOnFirstAnswerPart(t *testing.T) {
	const channelID, botID = "channel", "bot"
	const byline = "**Codex**\n\n"
	var posts []post
	var patched []string
	c := newClient("https://mattermost.test", "token")
	c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == "/api/v4/posts" {
			var sent post
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || sent.Props["override_username"] != "Codex" {
				t.Fatalf("expected an Automatic post: %+v (%v)", sent, err)
			}
			sent.ID, sent.UserID = strconv.Itoa(len(posts)+1), botID
			sent.Props = withoutIdentityOverride(sent.Props)
			posts = append(posts, sent)
			return receiptResponse(t, sent), nil
		}
		for i, saved := range posts {
			path := "/api/v4/posts/" + saved.ID
			switch {
			case req.Method == http.MethodGet && req.URL.Path == path:
				return receiptResponse(t, saved), nil
			case req.Method == http.MethodPut && req.URL.Path == path+"/patch":
				var repair post
				if err := json.NewDecoder(req.Body).Decode(&repair); err != nil {
					t.Fatal(err)
				}
				patched = append(patched, saved.ID)
				posts[i].Message, posts[i].Props = repair.Message, repair.Props
				return receiptResponse(t, posts[i]), nil
			}
		}
		t.Fatalf("unexpected Mattermost request: %s %s", req.Method, req.URL.Path)
		return nil, nil
	})

	service := New(Dependencies{})
	config := credentials.MattermostConfig{BotID: botID, PublicURL: "https://pandbox.test"}
	w := &worker{ctx: t.Context(), service: service, client: c, config: config}
	service.worker = w
	sender := testEventSender(w, channelID)
	sender.postLimit = len(byline) + 4
	room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
	}}
	event := conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "abcdtail"}}
	if result := sender.SendEvent(t.Context(), room, event); result.Outcome != delivery.Delivered {
		t.Fatalf("split answer did not deliver: %+v", result)
	}
	if len(posts) != 2 || posts[0].Message != byline+"abcd" || posts[1].Message != "tail" || posts[1].RootID != posts[0].ID ||
		len(patched) != 1 || patched[0] != posts[0].ID {
		t.Fatalf("wrong byline or thread after repair: posts=%+v patches=%v", posts, patched)
	}
}
