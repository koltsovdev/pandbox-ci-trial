package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestThinkingCardDeliveryAndCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   int
		replace bool
		writes  int
	}{
		{name: "one post", writes: 1},
		{name: "rate limited", first: http.StatusTooManyRequests, writes: 2},
		{name: "uncertain response", first: http.StatusBadGateway, writes: 2},
		{name: "success without post ID", first: http.StatusCreated, writes: 2},
		{name: "relink during rate limit", first: http.StatusTooManyRequests, replace: true, writes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room := conversation.Conversation{ID: "room", Status: conversation.StatusStopped, Participants: []conversation.Participant{
				{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}},
				{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "high"}},
			}}
			event := conversation.Event{Seq: 5, Type: conversation.EventAgentReasoning, Role: conversation.Peer, Agent: "codex",
				Full: true, Data: map[string]any{
					"item_id": "rs_1", "text": "@here " + strings.Repeat("é🧪", 20),
					"author_selection": map[string]any{"model": "gpt-6.1-sol", "effort": "high"},
				}}
			source := &restartConversations{current: room, wake: make(chan struct{}), events: []conversation.Event{event}}
			first := delivery.Checkpoint{Generation: "link-1", Seq: event.Seq - 1, Seeded: true}
			store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: room.ID}, cursor: first}
			writes := make(chan post, 4)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var p post
				if req.Method != http.MethodPost || req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
					t.Error("unexpected Mattermost request")
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				writes <- p
				if len(writes) == 1 && tc.first != 0 {
					if tc.replace {
						store.mu.Lock()
						store.cursor.Generation = "link-2"
						store.mu.Unlock()
					}
					out.WriteHeader(tc.first)
					if tc.first == http.StatusCreated {
						_, _ = out.Write([]byte("{}"))
					}
					return
				}
				p.ID = "thinking"
				_ = json.NewEncoder(out).Encode(p)
			}))
			t.Cleanup(server.Close)
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{}),
				config: credentials.MattermostConfig{PublicURL: "https://pandbox.example"}}
			sender := testEventSender(w, "channel")
			sender.postLimit = 52
			sender.checkLink = func(ctx context.Context) error {
				generation, err := store.MattermostLinkGeneration(ctx, store.link)
				if err != nil {
					return err
				}
				if generation != first.Generation {
					return delivery.ErrLinkChanged
				}
				return nil
			}
			replay := delivery.Reader{ConversationID: room.ID, Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: &sender}
			err := replay.Run(t.Context(), first)
			if tc.replace {
				if !errors.Is(err, delivery.ErrLinkChanged) || store.cursor.Seq != first.Seq {
					t.Fatalf("replaced link advanced cursor to %d, err: %v", store.cursor.Seq, err)
				}
			} else if err != nil || store.cursor.Seq != event.Seq {
				t.Fatalf("confirmed card cursor = %d, err: %v", store.cursor.Seq, err)
			}
			if len(writes) != tc.writes {
				t.Fatalf("got %d attempts, want %d", len(writes), tc.writes)
			}
			var pendingID string
			for len(writes) > 0 {
				p := <-writes
				if pendingID == "" {
					pendingID = p.PendingPostID
				}
				if p.ChannelID != store.link.ChannelID || p.Message != "" || pendingID == "" || p.PendingPostID != pendingID ||
					p.Props["override_username"] != "Peer · Codex · GPT-6.1 Sol" ||
					p.Props["override_icon_url"] != "https://pandbox.example/agent-icons/codex.png" {
					t.Fatalf("invalid post identity: %+v", p)
				}
				cards, _ := p.Props["attachments"].([]any)
				if len(cards) != 1 {
					t.Fatalf("attachments = %+v", cards)
				}
				card, _ := cards[0].(map[string]any)
				body, _ := card["text"].(string)
				if card["title"] != "Thinking" || body != "@\u200bhere é🧪é🧪…" || !utf8.ValidString(body) ||
					utf8.RuneCountInString("**Peer · Codex · GPT-6.1 Sol**\n\nThinking"+body) != sender.postLimit {
					t.Fatalf("invalid Thinking card: %+v", card)
				}
			}
		})
	}
}

func TestThinkingCardNeutralizesMentionsAndEmbeddedMarkup(t *testing.T) {
	const input = "@all <@user> ![photo](https://example.test/image) \x00"
	const want = "@\u200ball \\<@\u200buser\\> \\!\\[photo\\](https://example.test/image) "
	if got := cardPlainText.Replace(input); got != want {
		t.Fatalf("Thinking card text = %q, want %q", got, want)
	}
}
