package mattermost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMattermostWebInputQuotesAllPartsAndResumesWithoutRepeatingRoot(t *testing.T) {
	writes := make(chan post, 20)
	var refused atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p post
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&p) != nil {
			t.Errorf("unexpected write: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writes <- p
		if p.RootID != "" && refused.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		p.ID = p.PendingPostID
		_ = json.NewEncoder(w).Encode(p)
	}))
	defer server.Close()
	worker := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools | installation.ChatMessageBetweenAgents |
		installation.ChatMessageSystem})
	sender := testEventSender(worker, "channel")
	sender.postLimit = 64
	sink := replaySink{eventSender: &sender, key: deliveryWriteKey{link: Link{ChannelID: "channel", ConversationID: "room"},
		generation: "link", botID: "bot"}, writes: &replayWrites{receipts: map[deliveryWriteKey]*postReceipt{}}}
	current := conversation.Conversation{ID: "room"}
	event := conversation.Event{Seq: 1, Type: conversation.EventUserInput, Data: map[string]any{"text": "unmarked"}}
	if got := sink.SendEvent(t.Context(), current, event); got.Outcome != delivery.Ignored || len(writes) != 0 {
		t.Fatalf("unmarked input was not silent: %+v", got)
	}
	text := "/command @channel\n```\n" + strings.Repeat("Long 🧪\n", 15)
	event = conversation.Event{Seq: 2, Type: conversation.EventUserInput, Role: conversation.Peer, Data: map[string]any{"text": text, "from_web": true}}
	if got := sink.SendEvent(t.Context(), current, event); got.Outcome != delivery.Refused || !got.PartiallyDelivered {
		t.Fatalf("continuation should be retried: %+v", got)
	}
	root, declined := inboundReceive(t, writes), inboundReceive(t, writes)
	if got := sink.SendEvent(t.Context(), current, event); got.Outcome != delivery.Delivered {
		t.Fatalf("retry = %+v", got)
	}
	retry := inboundReceive(t, writes)
	if declined.PendingPostID != retry.PendingPostID || declined.Message != retry.Message {
		t.Fatalf("the continuation changed on retry: %+v / %+v", declined, retry)
	}
	posts := []post{root, retry}
	for len(writes) != 0 {
		posts = append(posts, <-writes)
	}
	if got := sink.SendEvent(t.Context(), current, event); got.Outcome != delivery.Delivered || len(writes) != 0 {
		t.Fatalf("a replay repeated already confirmed text: %+v", got)
	}
	var quoted strings.Builder
	for index, p := range posts {
		message := p.Message
		if index == 0 {
			heading := "Message from the web:\n"
			if !strings.HasPrefix(message, heading) || p.RootID != "" {
				t.Fatalf("neutral root = %+v", p)
			}
			message = strings.TrimPrefix(message, heading)
		} else if p.RootID != root.PendingPostID {
			t.Fatalf("continuation escaped its thread: %+v", p)
		}
		if !strings.HasPrefix(message, codeQuoteStart) || !strings.HasSuffix(message, codeQuoteEnd) ||
			strings.Contains(message, "@channel") || utf8.RuneCountInString(p.Message) > sender.postLimit {
			t.Fatalf("invalid quote: %+v", p)
		}
		quoted.WriteString(strings.TrimSuffix(strings.TrimPrefix(message, codeQuoteStart), codeQuoteEnd))
	}
	if strings.ReplaceAll(quoted.String(), "\u200b", "") != text {
		t.Fatalf("quote lost input: %q", quoted.String())
	}
}

func TestMattermostSandboxMessagesUseNeutralRootsAndReplayOnce(t *testing.T) {
	writes := make(chan post, 32)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.Method != http.MethodPost || req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("unexpected Mattermost write: %s %s", req.Method, req.URL.Path)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		p.ID = p.PendingPostID
		writes <- p
		_ = json.NewEncoder(out).Encode(p)
	}))
	t.Cleanup(server.Close)

	message := strings.Repeat("A longer reply 📬\n", 10)
	incoming := conversation.Event{Seq: 3, Role: conversation.Primary, Type: conversation.EventSandboxMessage, Data: map[string]any{
		"direction": "received", "message_id": "reply", "text": message,
		"from": bson.D{{Key: "sandbox", Value: "europa"}}, "to": bson.D{{Key: "sandbox", Value: "io"}},
	}}
	source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: 6}, wake: make(chan struct{}),
		events: []conversation.Event{
			{Seq: 1, Type: conversation.EventUserInput, Data: map[string]any{"text": "The owner's own text"}},
			{Seq: 2, Type: conversation.EventAgentText, Role: conversation.Primary, Agent: "codex", Data: map[string]any{"text": "A local anchor"}},
			incoming, incoming,
			{Seq: 4, Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "reply", "to": "primary"}},
			{Seq: 5, Type: conversation.EventSandboxMessage, Role: conversation.Primary, Data: map[string]any{
				"direction": "sent", "admission": "unconfirmed", "from": bson.M{"sandbox": "io"}, "to": map[string]any{"sandbox": "europa"}, "text": "OK?",
			}},
			{Seq: 6, Type: conversation.EventSandboxMessageRefused, Data: map[string]any{"code": "messenger_unavailable", "sandbox": "europa"}},
		}}
	service := New(Dependencies{})
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: service, identityResult: identitySupported}
	service.worker = w
	sender := testEventSender(w, "channel")
	sender.postLimit = 72
	store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
	reader := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: &sender}
	for range 2 {
		if err := reader.Run(t.Context(), store.cursor); err != nil || store.cursor.Seq != 6 {
			t.Fatalf("checkpoint=%+v, error=%v", store.cursor, err)
		}
	}
	anchor := inboundReceive(t, writes)
	if anchor.Message != "A local anchor" || anchor.RootID != "" || anchor.Props["override_username"] != "Codex" {
		t.Fatalf("expected the local agent's anchor: %+v", anchor)
	}
	var posts []post
	for len(writes) > 0 {
		posts = append(posts, <-writes)
	}
	if len(posts) < 3 || posts[0].RootID != "" {
		t.Fatalf("expected one split root and one additional message: %+v", posts)
	}
	for _, p := range posts {
		if p.ChannelID != "channel" || p.ID == "" || len(p.Props) != 0 || utf8.RuneCountInString(p.Message) > sender.postLimit {
			t.Fatalf("invalid neutral Mattermost post: %+v", p)
		}
	}
	joined := posts[0].Message
	for _, continuation := range posts[1 : len(posts)-1] {
		if continuation.RootID != posts[0].ID {
			t.Fatalf("continuation escaped its thread: %+v", continuation)
		}
		joined += continuation.Message
	}
	if last := posts[len(posts)-1]; joined != "europa → io: "+message || last.RootID != "" || last.Message != "io → europa (Pandbox could not confirm that it was admitted): OK?" {
		t.Fatalf("rendered incoming %q, outgoing %+v", joined, last)
	}
	if sender.placement.Anchor(conversation.Peer) != "" || sender.placement.Anchor(conversation.Primary) != anchor.ID || w.identityResult != identitySupported {
		t.Fatalf("neutral text changed agent state: anchors=%v, identity=%q", sender.placement, w.identityResult)
	}
}
