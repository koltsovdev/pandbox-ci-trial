package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type inboundCredentials struct {
	credentials.Repository
	mu       sync.Mutex
	record   credentials.Record
	failSave atomic.Bool
	failRead atomic.Bool
}

func (c *inboundCredentials) CredentialByID(context.Context, string) (credentials.Record, error) {
	if c.failRead.Swap(false) {
		return credentials.Record{}, errors.New("credential read is unavailable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record, nil
}

func (c *inboundCredentials) UpsertCredential(_ context.Context, record credentials.Record) error {
	if c.failSave.Swap(false) {
		return errors.New("binding write is unavailable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.record = record
	return nil
}

type inboundLinks struct{ Links }

func (inboundLinks) MattermostLinks(context.Context, string) ([]Link, error) { return nil, nil }
func (inboundLinks) MattermostLink(_ context.Context, scope, channel string) (Link, error) {
	if channel == "room" || channel == "other-room" {
		return Link{Instance: scope, ChannelID: channel, ConversationID: channel + "-conversation"}, nil
	}
	return Link{}, ErrNoLink
}

func (inboundLinks) MattermostCheckpoint(_ context.Context, link Link) (OutputCheckpoint, error) {
	return OutputCheckpoint{Checkpoint: delivery.Checkpoint{Generation: link.ChannelID, Seeded: true}}, nil
}

func (s inboundLinks) MattermostLinkGeneration(ctx context.Context, link Link) (string, error) {
	checkpoint, err := s.MattermostCheckpoint(ctx, link)
	return checkpoint.Generation, err
}

func (inboundLinks) AdvanceMattermostCheckpoint(context.Context, Link, delivery.Checkpoint, uint64, *OutputThreads) (bool, error) {
	return true, nil
}

type inboundConversations struct {
	Conversations
	input chan conversation.SendRequest
}

func (e inboundConversations) SendMessage(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
	e.input <- request
	return conversation.Message{}, nil
}
func (inboundConversations) Get(_ context.Context, _, id string) (conversation.Conversation, error) {
	return conversation.Conversation{ID: id, Status: conversation.StatusActive}, nil
}
func (inboundConversations) Events(_ context.Context, _, id string, _ uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	return nil, nil, conversation.Conversation{ID: id, Status: conversation.StatusActive}, nil
}
func (inboundConversations) ReleaseWaiter(string, <-chan struct{}) {}

type inboundFixture struct {
	t            *testing.T
	ctx          context.Context
	service      *Service
	credentials  *inboundCredentials
	input        chan conversation.SendRequest
	connections  chan *websocket.Conn
	sentPosts    chan post
	channelReads chan string
	patched      chan string
	sourcePosts  sync.Map
}

func newInboundFixture(t *testing.T) *inboundFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	f := &inboundFixture{t: t, ctx: ctx, credentials: &inboundCredentials{},
		input: make(chan conversation.SendRequest, 16), connections: make(chan *websocket.Conn, 4),
		sentPosts: make(chan post, 16), channelReads: make(chan string, 32), patched: make(chan string, 16)}
	server := httptest.NewServer(http.HandlerFunc(f.serveMattermost))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	vault, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	credentialService, err := credentials.NewService(f.credentials, vault)
	if err != nil {
		t.Fatal(err)
	}
	f.service = New(Dependencies{Credentials: credentialService, Links: inboundLinks{}, Conversations: inboundConversations{input: f.input}})
	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: server.URL, BotID: "bot", BotUsername: "pandbox", BotToken: "test-bot"}
	if err := f.service.save(ctx, "owner", config); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.service.Run(ctx, "owner")
	}()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

func (f *inboundFixture) serveMattermost(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-bot" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	encode := json.NewEncoder(w).Encode
	switch r.URL.Path {
	case "/api/v4/websocket":
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		f.connections <- conn
		_, _, _ = conn.Read(f.ctx)
	case "/api/v4/users/bot/channels":
		_ = encode([]channel{})
	case "/api/v4/config/client":
		_ = encode(map[string]string{"MaxPostSize": "16383"})
	case "/api/v4/channels/owner-dm/members":
		_ = encode([]map[string]string{{"user_id": "bot"}, {"user_id": "chat-owner"}})
	case "/api/v4/channels/wrong-dm/members":
		_ = encode([]map[string]string{{"user_id": "bot"}, {"user_id": "other-user"}})
		f.channelReads <- "wrong-dm membership"
	case "/api/v4/posts":
		var p post
		_ = json.NewDecoder(r.Body).Decode(&p)
		f.sentPosts <- p
		_ = encode(post{ID: "controls-" + p.ChannelID})
	default:
		if id, ok := strings.CutPrefix(r.URL.Path, "/api/v4/channels/"); ok {
			kind := "P"
			if strings.HasSuffix(id, "-dm") {
				kind = "D"
			}
			_ = encode(channel{ID: id, Type: kind})
			f.channelReads <- id
		} else if id, ok := strings.CutPrefix(r.URL.Path, "/api/v4/posts/"); ok {
			if r.Method == http.MethodGet {
				if source, ok := f.sourcePosts.Load(id); ok {
					_ = encode(source)
				} else {
					http.NotFound(w, r)
				}
				return
			}
			f.patched <- strings.TrimSuffix(id, "/patch")
			w.WriteHeader(http.StatusOK)
		} else {
			http.NotFound(w, r)
		}
	}
}

func inboundReceive[T any](t *testing.T, input <-chan T) T {
	t.Helper()
	select {
	case value := <-input:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for the Mattermost worker")
		var zero T
		return zero
	}
}

func (f *inboundFixture) code() string {
	f.t.Helper()
	code, err := f.service.IssueCode(f.ctx, "owner")
	if err != nil {
		f.t.Fatal(err)
	}
	return code.Value
}

func (f *inboundFixture) expectCodeSpent() {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		settings, err := f.service.Settings(f.ctx, "owner")
		if err != nil || settings.BoundUserID != "" {
			f.t.Fatalf("a rejected code bound the owner: %+v %v", settings, err)
		}
		if settings.BindingCodeExpiresAt == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatal("a code exposed outside the direct conversation was still usable")
}

func (f *inboundFixture) emit(conn *websocket.Conn, p post) {
	f.t.Helper()
	if p.CreateAt == 0 {
		p.CreateAt = time.Now().UnixMilli()
	}
	f.sourcePosts.Store(p.ID, p)
	value, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	f.event(conn, map[string]any{"event": "posted", "data": map[string]string{"post": string(value), "channel_type": p.channelType}})
}

func (f *inboundFixture) event(conn *websocket.Conn, event map[string]any) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 4*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, event); err != nil {
		f.t.Fatal(err)
	}
}

func TestSocketBindsOnlyInTheBotDMAndOrdersOwnerPostsPerRoom(t *testing.T) {
	f := newInboundFixture(t)
	conn := inboundReceive(t, f.connections)
	code := f.code()
	f.emit(conn, post{ID: "shared-code", UserID: "chat-owner", ChannelID: "room", Message: code})
	if channel := inboundReceive(t, f.channelReads); channel != "room" {
		t.Fatalf("shared code channel read = %q", channel)
	}
	f.emit(conn, post{ID: "already-exposed-code", UserID: "chat-owner", ChannelID: "owner-dm", Message: code})
	f.expectCodeSpent()
	code = f.code()
	f.emit(conn, post{ID: "wrong-dm-code", UserID: "chat-owner", ChannelID: "wrong-dm", Message: code})
	// The queued duplicate can still verify its channel before the shared
	// issuance check rejects it.
	for channel := inboundReceive(t, f.channelReads); channel != "wrong-dm"; channel = inboundReceive(t, f.channelReads) {
		if channel != "owner-dm" {
			t.Fatalf("unexpected direct channel read = %q", channel)
		}
	}
	_ = inboundReceive(t, f.channelReads) // wrong DM membership request
	f.expectCodeSpent()
	code = f.code()
	f.emit(conn, post{ID: "owner-dm-code", UserID: "chat-owner", ChannelID: "owner-dm", Message: code})
	if p := inboundReceive(t, f.sentPosts); p.ChannelID != "owner-dm" || p.Message != "Your Mattermost account is now connected to Pandbox." {
		t.Fatalf("wrong binding result: %+v", p)
	}
	if settings, err := f.service.Settings(f.ctx, "owner"); err != nil || settings.BoundUserID != "chat-owner" {
		t.Fatalf("owner binding was not stored: %+v %v", settings, err)
	}
	f.event(conn, map[string]any{"event": "hello"})

	f.service.mu.Lock()
	w := f.service.worker
	f.service.mu.Unlock()
	r := w.room("room")
	r.mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.mu.Unlock()
		}
	}()
	// An action holds this lock while a V1 create or close is in flight.
	// Another room can still receive messages without opening a control post.
	f.emit(conn, post{ID: "first", UserID: "chat-owner", ChannelID: "room", Message: "first"})
	f.emit(conn, post{ID: "stranger", UserID: "other-user", ChannelID: "room", Message: "refused"})
	f.emit(conn, post{ID: "webhook", UserID: "chat-owner", ChannelID: "room", Message: "refused", Props: map[string]any{"from_webhook": "true"}})
	f.emit(conn, post{ID: "system", UserID: "chat-owner", ChannelID: "room", Message: "refused", Type: "system_message"})
	f.emit(conn, post{ID: "file", UserID: "chat-owner", ChannelID: "room", Message: "refused", FileIDs: []string{"file-id"}})
	f.emit(conn, post{ID: "second", UserID: "chat-owner", ChannelID: "room", Message: "second"})
	f.emit(conn, post{ID: "other", UserID: "chat-owner", ChannelID: "other-room", Message: "other"})
	f.event(conn, map[string]any{"event": "user_added", "data": map[string]string{"user_id": "bot"},
		"broadcast": map[string]string{"channel_id": "new-room"}})
	if got := inboundReceive(t, f.input); got.ConversationID != "other-room-conversation" || got.Text != "other" {
		t.Fatalf("unexpected message while another channel was busy: %+v", got)
	}

	r.mu.Unlock()
	locked = false
	for _, id := range []string{"first", "second"} {
		if got := inboundReceive(t, f.input); got.ConversationID != "room-conversation" ||
			got.To != conversation.Primary || got.Text != id || got.IdempotencyKey != w.key("message", id) {
			t.Fatalf("unexpected message for %s: %+v", id, got)
		}
	}
	for p := inboundReceive(t, f.sentPosts); ; p = inboundReceive(t, f.sentPosts) {
		if p.ChannelID == "room" && strings.Contains(p.Message, "Pandbox could not prepare the attachments") {
			break
		}
	}
	select {
	case id := <-f.patched:
		t.Fatalf("ordinary input or membership emitted unexpected room controls: %s", id)
	default:
	}
}

func TestSocketRequiresNewCodeAfterAnUnconfirmedBindingWrite(t *testing.T) {
	f := newInboundFixture(t)
	conn := inboundReceive(t, f.connections)
	code := f.code()
	f.credentials.failSave.Store(true)
	f.emit(conn, post{ID: "first-code", UserID: "chat-owner", ChannelID: "owner-dm", Message: code})
	if p := inboundReceive(t, f.sentPosts); p.Message != "Pandbox could not confirm the binding. Check the Mattermost settings in Pandbox." {
		t.Fatalf("binding failure was not reported: %+v", p)
	}
	next := inboundReceive(t, f.connections)
	config, err := f.service.config(f.ctx, "owner")
	if err != nil || config.BoundUserID != "" || f.service.codes.Matches(instance(config), code) {
		t.Fatalf("failed binding kept an owner or left the code reusable: %v", err)
	}
	f.emit(next, post{ID: "used-code", UserID: "chat-owner", ChannelID: "owner-dm", Message: code})
	f.emit(next, post{ID: "second-code", UserID: "chat-owner", ChannelID: "owner-dm", Message: f.code()})
	if p := inboundReceive(t, f.sentPosts); p.Message != "Your Mattermost account is now connected to Pandbox." {
		t.Fatalf("new code did not bind the owner: %+v", p)
	}
}

func TestSocketDebitsEligibleWrongCodesAcrossDirectSenders(t *testing.T) {
	f := newInboundFixture(t)
	conn := inboundReceive(t, f.connections)
	code := f.code()
	wrong := "999999"
	if code == wrong {
		wrong = "000000"
	}
	first := post{ID: "wrong-1", UserID: "chat-owner", ChannelID: "owner-dm", Message: wrong, channelType: "D"}
	f.emit(conn, first)
	f.emit(conn, first) // a duplicated delivery
	f.emit(conn, post{ID: "wrong-room", UserID: "chat-owner", ChannelID: "room", Message: wrong, channelType: "P"})
	f.emit(conn, post{ID: "wrong-2", UserID: "other-user", ChannelID: "wrong-dm", Message: wrong, channelType: "D"})
	f.emit(conn, post{ID: "wrong-3", UserID: "chat-owner", ChannelID: "owner-dm", Message: wrong, channelType: "D"})
	f.emit(conn, post{ID: "wrong-4", UserID: "other-user", ChannelID: "wrong-dm", Message: wrong, channelType: "D"})
	for range 7 {
		inboundReceive(t, f.channelReads)
	}
	if settings, err := f.service.Settings(f.ctx, "owner"); err != nil || settings.BindingCodeExpiresAt == nil || settings.BoundUserID != "" {
		t.Fatal("the duplicate, group message or four wrong DMs incorrectly spent the challenge")
	}
	f.emit(conn, post{ID: "wrong-5", UserID: "chat-owner", ChannelID: "owner-dm", Message: wrong, channelType: "D"})
	f.expectCodeSpent()
	if _, err := f.service.IssueCode(f.ctx, "owner"); !errors.Is(err, chatintegrations.ErrBindingAttemptsExhausted) {
		t.Fatalf("reissue bypassed the shared attempt budget: %v", err)
	}
}

func TestSocketIgnoresCodeMessagesSentBeforeIssue(t *testing.T) {
	f := newInboundFixture(t)
	conn := inboundReceive(t, f.connections)
	oldAt := time.Now().Add(-time.Second).UnixMilli()
	code := f.code()
	f.emit(conn, post{ID: "old-group", UserID: "other-user", ChannelID: "room", Message: code, CreateAt: oldAt, channelType: "P"})
	f.emit(conn, post{ID: "old-match", UserID: "other-user", ChannelID: "wrong-dm", Message: code, CreateAt: oldAt, channelType: "D"})
	wrong := "999999"
	if code == wrong {
		wrong = "000000"
	}
	for i := range 5 {
		f.emit(conn, post{ID: fmt.Sprintf("old-guess-%d", i), UserID: "other-user", ChannelID: "wrong-dm",
			Message: wrong, CreateAt: oldAt, channelType: "D"})
	}
	f.emit(conn, post{ID: "fresh-match", UserID: "chat-owner", ChannelID: "owner-dm", Message: code, channelType: "D"})
	if reply := inboundReceive(t, f.sentPosts); reply.ChannelID != "owner-dm" ||
		reply.Message != "Your Mattermost account is now connected to Pandbox." {
		t.Fatal("a stored message changed the pending binding")
	}
	settings, err := f.service.Settings(f.ctx, "owner")
	if err != nil || settings.BoundUserID != "chat-owner" || settings.BindingCodeExpiresAt != nil {
		t.Fatal("the fresh DM did not link the owner")
	}
}

type roomInputConversations struct {
	*restartConversations
	input chan conversation.SendRequest
}

func (c *roomInputConversations) SendMessage(_ context.Context, req conversation.SendRequest) (conversation.Message, error) {
	c.input <- req
	return conversation.Message{ID: req.Text, State: conversation.MessageAccepted}, nil
}

func roomInputTestServer(t *testing.T, sources ...post) (*httptest.Server, <-chan post) {
	t.Helper()
	posted := make(chan post, 8)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/room":
			_ = reply.Encode(channel{ID: "room", Type: "P"})
		case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner", "/api/v4/posts/controls/patch":
		case "/api/v4/channels/room/posts":
			_ = reply.Encode(receiptPage())
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/posts":
			var p post
			_ = json.NewDecoder(req.Body).Decode(&p)
			if p.PendingPostID != "" || p.Message != "Pandbox" {
				posted <- p
			}
			p.ID = "controls"
			_ = reply.Encode(p)
		default:
			for _, source := range sources {
				if req.Method == http.MethodGet && req.URL.Path == "/api/v4/posts/"+source.ID {
					_ = reply.Encode(source)
					return
				}
			}
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	t.Cleanup(server.Close)
	return server, posted
}
