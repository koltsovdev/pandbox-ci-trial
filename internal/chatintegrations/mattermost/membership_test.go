package mattermost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

type reconnectConversations struct {
	Conversations
	lookups []string
	sent    []conversation.SendRequest
	creates int
}

func (c *reconnectConversations) Create(context.Context, conversation.CreateRequest) (conversation.Conversation, error) {
	c.creates++
	return conversation.Conversation{ID: "created-room", Status: conversation.StatusActive}, nil
}

func (c *reconnectConversations) Get(_ context.Context, _, id string) (conversation.Conversation, error) {
	c.lookups = append(c.lookups, id)
	return conversation.Conversation{ID: id, Status: conversation.StatusActive}, nil
}

func (c *reconnectConversations) SendMessage(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
	c.sent = append(c.sent, request)
	return conversation.Message{}, nil
}

func (*reconnectConversations) Events(context.Context, string, string, uint64, int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	return nil, nil, conversation.Conversation{Status: conversation.StatusActive}, nil
}

func (*reconnectConversations) ReleaseWaiter(string, <-chan struct{}) {}

func connectMembershipTestWorker(t *testing.T, service *Service, address string) *worker {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	config := credentials.MattermostConfig{ServerURL: address, BotID: "new-bot", BotToken: "new-bot-token", BoundUserID: "new-owner"}
	scope := instance(config)
	w := &worker{service: service, ctx: ctx, cancel: cancel, config: config, scope: scope, server: linkScope(address), owner: "owner",
		bound: chatintegrations.Binding{Instance: scope, UserID: config.BoundUserID}, client: newClient(address, config.BotToken),
		outputPacer: delivery.NewPacer(0, nil)}
	t.Cleanup(func() { cancel(); w.tasks.Wait() })
	service.mu.Lock()
	service.worker = w
	service.mu.Unlock()
	return w
}

func connectMembershipTestServer(t *testing.T, service *Service, server *httptest.Server) *worker {
	t.Helper()
	w := connectMembershipTestWorker(t, service, server.URL)
	w.client.http.Transport = server.Client().Transport
	return w
}

func TestLinkedRoomRequiresMembershipAfterReconnect(t *testing.T) {
	var botMember, ownerMember atomic.Bool
	var servicePosts atomic.Int32
	send := post{ID: "from-owner", UserID: "new-owner", ChannelID: "channel", Message: "Continue here"}
	server := http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		if req.Header.Get("Authorization") != "Bearer new-bot-token" {
			out.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch req.URL.Path {
		case "/api/v4/channels/channel":
			_ = reply.Encode(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/new-bot":
			if !botMember.Load() {
				http.NotFound(out, req)
			}
		case "/api/v4/channels/channel/members/new-owner":
			if !ownerMember.Load() {
				out.WriteHeader(http.StatusForbidden)
			}
		case "/api/v4/users/new-bot/channels":
			_ = reply.Encode([]channel{})
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/posts/" + send.ID:
			_ = reply.Encode(send)
		case "/api/v4/posts":
			servicePosts.Add(1)
			_ = reply.Encode(post{ID: "control-post"})
		case "/api/v4/posts/control-post/patch":
			servicePosts.Add(1)
		default:
			http.NotFound(out, req)
		}
	})
	original := httptest.NewServer(server)
	defer original.Close()
	another := httptest.NewServer(server)
	defer another.Close()
	link := Link{Instance: linkScope(original.URL), ChannelID: "channel", ConversationID: "existing-room"}
	conversations := &reconnectConversations{}
	service := New(Dependencies{Links: &replayLinkStore{link: link}, Conversations: conversations})
	w := connectMembershipTestWorker(t, service, original.URL)
	r := w.room(link.ChannelID)

	ownerMember.Store(true)
	w.discover()
	w.onPost(r, send)
	if len(conversations.sent) != 0 || servicePosts.Load() != 0 {
		t.Fatal("new bot outside the channel received linked room traffic")
	}
	botMember.Store(true)
	ownerMember.Store(false)
	w.discover()
	w.onPost(r, send)
	if len(conversations.sent) != 0 || servicePosts.Load() != 0 {
		t.Fatal("owner outside the channel received linked room traffic")
	}
	ownerMember.Store(true)
	w.discover()
	w.onPost(r, send)
	if r.output.Reader == nil || len(conversations.lookups) != 1 ||
		conversations.lookups[0] != link.ConversationID || len(conversations.sent) != 1 ||
		conversations.sent[0].ConversationID != link.ConversationID {
		t.Fatalf("membership did not resume the original room: reader=%+v lookups=%v sent=%+v", r.output.Reader, conversations.lookups, conversations.sent)
	}
	botMember.Store(false)
	w.discover()
	if r.output.Reader == nil || r.interaction != nil {
		t.Fatal("confirmed loss must clear the buttons and keep the retry reader")
	}
	w.cancel()
	w.tasks.Wait()

	botMember.Store(true)
	w = connectMembershipTestWorker(t, service, another.URL)
	r = w.room(link.ChannelID)
	w.discover()
	w.onPost(r, send)
	if r.output.Reader != nil || len(conversations.lookups) != 1 || len(conversations.sent) != 1 {
		t.Fatal("a different Mattermost server resumed the original link")
	}
}

func TestTransientMembershipFailureReportsWhatHappened(t *testing.T) {
	for _, test := range []struct {
		name   string
		linked bool
		files  []string
		create bool
		want   string
	}{
		{name: "owner post", linked: true, want: "Pandbox could not verify access to this channel. Your post was not sent to the agent."},
		{name: "unlinked channel"},
		{name: "file", linked: true, files: []string{"file"}, want: "Pandbox could not verify access to this channel. Your post was not sent to the agent."},
		{name: "created room", create: true, want: "Pandbox created the room but could not confirm channel access. Check the room in Pandbox before starting New again."},
	} {
		t.Run(test.name, func(t *testing.T) {
			posts := make(chan post, 8)
			var ownerChecks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/api/v4/channels/channel":
					_ = json.NewEncoder(out).Encode(channel{ID: "channel", Type: "P"})
				case "/api/v4/channels/channel/members/new-bot":
					out.WriteHeader(http.StatusOK)
				case "/api/v4/channels/channel/members/new-owner":
					if test.create && ownerChecks.Add(1) == 1 {
						out.WriteHeader(http.StatusOK)
						return
					}
					out.WriteHeader(http.StatusBadGateway)
				case "/api/v4/config/client":
					_ = json.NewEncoder(out).Encode(map[string]string{"MaxPostSize": "16383"})
				case "/api/v4/posts/wizard/patch":
					out.WriteHeader(http.StatusOK)
				case "/api/v4/posts":
					var sent post
					if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&sent) != nil {
						t.Errorf("invalid Mattermost post: %s %s", req.Method, req.URL.Path)
					}
					posts <- sent
					_ = json.NewEncoder(out).Encode(post{ID: "notice"})
				default:
					t.Errorf("unexpected Mattermost request: %s %s", req.Method, req.URL.Path)
					http.NotFound(out, req)
				}
			}))
			t.Cleanup(server.Close)
			links := &replayLinkStore{}
			if test.linked {
				links.link = Link{Instance: linkScope(server.URL), ChannelID: "channel", ConversationID: "existing-room"}
			}
			conversations := &reconnectConversations{}
			fixture := &roomSettingsFixture{}
			recent := fixture.seedRecent(t)
			service := New(Dependencies{Links: links, Conversations: conversations, Profiles: fixture, Repositories: roomFixtureRepositories{fixture},
				Integrations: func(context.Context, string) (integrations.Status, error) {
					var status integrations.Status
					status.Codex.CanLaunch, status.Claude.CanLaunch = true, true
					return status, nil
				}})
			w := connectMembershipTestWorker(t, service, server.URL)
			r := w.room("channel")
			if test.create {
				r.postID = "wizard"
				w.createRoom(w.ctx, r, wizard{recent: &wizardRecentChoice{entry: recent.Configuration}}, "create")
				if conversations.creates != 1 || links.link.ConversationID != "created-room" {
					t.Fatalf("create or link was lost: creates=%d link=%+v", conversations.creates, links.link)
				}
			} else {
				w.onPost(r, post{ID: "from-owner", ChannelID: r.id, UserID: "new-owner", Message: "Private prompt", FileIDs: test.files})
			}
			if r.interaction != nil || len(conversations.lookups) != 0 || len(conversations.sent) != 0 {
				t.Fatal("unconfirmed access allowed room traffic or controls")
			}
			if test.want == "" {
				if len(posts) != 0 {
					t.Fatalf("unlinked channel received an unsolicited post: %+v", <-posts)
				}
				return
			}
			if len(posts) != 1 {
				t.Fatalf("got %d service posts, want one notice", len(posts))
			}
			if sent := <-posts; sent.ChannelID != r.id || sent.Message != test.want || len(sent.Props) != 0 {
				t.Fatalf("unexpected notice: %+v", sent)
			}
		})
	}
}
