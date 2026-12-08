package mattermost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestMattermostConfigureRecoversAVisiblePostWithoutAnotherWrite(t *testing.T) {
	var attempts atomic.Int32
	var restored atomic.Bool
	var historyMu sync.Mutex
	var saved post
	paused := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/users/me":
			_ = reply.Encode(user{ID: "bot", Username: "bot", IsBot: true})
		case "/api/v4/channels/channel":
			_ = reply.Encode(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/bot", "/api/v4/channels/channel/members/member":
		case "/api/v4/channels/channel/posts":
			historyMu.Lock()
			defer historyMu.Unlock()
			if saved.ID == "" {
				_ = reply.Encode(receiptPage())
			} else if !restored.Load() {
				out.WriteHeader(http.StatusForbidden)
			} else {
				_ = reply.Encode(receiptPage(saved))
			}
		case "/api/v4/channels/direct":
			_ = reply.Encode(channel{ID: "direct", Type: "D"})
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/websocket":
			out.WriteHeader(http.StatusServiceUnavailable)
		case "/api/v4/posts":
			var sent post
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Errorf("decode post: %v", err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
			if sent.ChannelID == "direct" {
				sent.ID = "notice"
				_ = reply.Encode(sent)
				select {
				case paused <- struct{}{}:
				default:
				}
				return
			}
			sent.ID, sent.UserID = "visible", "bot"
			historyMu.Lock()
			saved = sent
			historyMu.Unlock()
			attempts.Add(1)
			out.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: "https://old.pandbox.example",
		BotID: "bot", BotUsername: "bot", BotToken: "fixture-token", BoundUserID: "member"}
	s := disconnectService(t, &disconnectCredentials{}, config)
	source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped}}
	source.publish(1, "One visible update")
	link := Link{Instance: linkScope(server.URL), ChannelID: "channel", ConversationID: "room"}
	store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	s.deps.Links, s.deps.Conversations = store, source
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx, "owner")
	}()
	defer func() { cancel(); <-done }()

	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("the uncertain write did not pause after access was lost")
	}
	const newPublicURL = "https://new.pandbox.example"
	restored.Store(true)
	if _, err := s.Configure(t.Context(), "owner", SettingsInput{ServerURL: server.URL, PublicURL: newPublicURL}); err != nil {
		t.Fatal(err)
	}
	deadline, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	for {
		checkpoint, err := store.MattermostCheckpoint(deadline, link)
		if err != nil {
			t.Fatal(err)
		}
		if checkpoint.Seq == 1 {
			break
		}
		if !wait(deadline, 5*time.Millisecond) {
			t.Fatal("replacement worker did not confirm the original publication")
		}
	}
	if attempts.Load() != 1 {
		t.Fatalf("worker replacement submitted the same output %d times", attempts.Load())
	}
}
