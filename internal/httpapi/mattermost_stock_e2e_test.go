package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type stockMattermost struct {
	t      *testing.T
	ctx    context.Context
	server string
	client http.Client
}

func (s *stockMattermost) request(method, path, token string, input, output any, want int) http.Header {
	s.t.Helper()
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			s.t.Fatal(err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(s.ctx, method, s.server+"/api/v4"+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatalf("stock %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		s.t.Fatalf("stock %s %s returned %d, want %d", method, path, resp.StatusCode, want)
	}
	if output != nil {
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
			s.t.Fatalf("decode stock %s %s: %v", method, path, err)
		}
	}
	return resp.Header
}

type stockMattermostAccount struct{ id, token string }

func (s *stockMattermost) login(username, password string) stockMattermostAccount {
	s.t.Helper()
	var user struct{ ID string }
	headers := s.request(http.MethodPost, "/users/login", "", map[string]string{"login_id": username, "password": password}, &user, 200)
	account := stockMattermostAccount{id: user.ID, token: headers.Get("Token")}
	if account.id == "" || account.token == "" {
		s.t.Fatal("stock login returned no account or session")
	}
	return account
}

func (s *stockMattermost) bot(admin stockMattermostAccount, username string) stockMattermostAccount {
	s.t.Helper()
	var createdBot struct {
		UserID string `json:"user_id"`
	}
	s.request(http.MethodPost, "/bots", admin.token, map[string]string{"username": username, "display_name": "Fixture Pandbox"}, &createdBot, 201)
	var accessToken struct{ Token string }
	s.request(http.MethodPost, "/users/"+createdBot.UserID+"/tokens", admin.token, map[string]string{"description": "Pandbox stock Mattermost fixture"}, &accessToken, 200)
	return stockMattermostAccount{id: createdBot.UserID, token: accessToken.Token}
}

func (s *stockMattermost) team(admin stockMattermostAccount, name string, accounts ...stockMattermostAccount) string {
	s.t.Helper()
	var team struct{ ID string }
	s.request(http.MethodPost, "/teams", admin.token, map[string]string{"name": name, "display_name": name, "type": "I"}, &team, 201)
	for _, account := range accounts {
		s.request(http.MethodPost, "/teams/"+team.ID+"/members", admin.token,
			map[string]string{"team_id": team.ID, "user_id": account.id}, nil, 201)
	}
	return team.ID
}

func (s *stockMattermost) channel(admin stockMattermostAccount, team, name string, accounts ...stockMattermostAccount) string {
	s.t.Helper()
	var channel struct{ ID string }
	s.request(http.MethodPost, "/channels", admin.token, map[string]string{
		"team_id": team, "name": name, "display_name": name, "type": "P", "header": "Manual header",
	}, &channel, 201)
	for _, account := range accounts {
		s.request(http.MethodPost, "/channels/"+channel.ID+"/members", admin.token, map[string]string{"user_id": account.id}, nil, 201)
	}
	return channel.ID
}

// Use the stock scheme and make channel property permissions explicit for the
// proof. The bot has ordinary membership in both channels and one scoped role.
func (s *stockMattermost) headerPermissions(admin, bot stockMattermostAccount, allowedChannels ...string) {
	s.t.Helper()
	const permission = "manage_private_channel_properties"
	for _, name := range []string{"channel_user", "channel_admin"} {
		var role struct {
			ID          string
			Permissions []string
		}
		s.request(http.MethodGet, "/roles/name/"+name, admin.token, nil, &role, 200)
		has := slices.Contains(role.Permissions, permission)
		shouldHave := name == "channel_admin"
		if has == shouldHave {
			continue
		}
		if shouldHave {
			role.Permissions = append(role.Permissions, permission)
		} else {
			role.Permissions = slices.DeleteFunc(role.Permissions, func(value string) bool { return value == permission })
		}
		s.request(http.MethodPut, "/roles/"+role.ID+"/patch", admin.token, map[string][]string{"permissions": role.Permissions}, nil, 200)
	}
	for _, channel := range allowedChannels {
		s.request(http.MethodPut, "/channels/"+channel+"/members/"+bot.id+"/schemeRoles", admin.token,
			map[string]bool{"scheme_user": true, "scheme_admin": true}, nil, 200)
	}
}

type mattermostStockRooms struct {
	mattermost.Conversations
	mu      sync.Mutex
	rooms   map[string]conversation.Conversation
	waiters map[string]map[chan struct{}]struct{}
}

func (r *mattermostStockRooms) Get(_ context.Context, owner, id string) (conversation.Conversation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	room, exists := r.rooms[id]
	if owner != auth.OwnerID || !exists {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	return room, nil
}

func (r *mattermostStockRooms) WatchEvents(_ context.Context, owner, id string) (<-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.rooms[id]; owner != auth.OwnerID || !exists {
		return nil, conversation.ErrNotFound
	}
	wake := make(chan struct{})
	if r.waiters[id] == nil {
		r.waiters[id] = make(map[chan struct{}]struct{})
	}
	r.waiters[id][wake] = struct{}{}
	return wake, nil
}

func (r *mattermostStockRooms) Events(ctx context.Context, owner, id string, _ uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	room, err := r.Get(ctx, owner, id)
	return nil, nil, room, err
}

func (r *mattermostStockRooms) ReleaseWaiter(id string, wake <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for waiter := range r.waiters[id] {
		if waiter == wake {
			delete(r.waiters[id], waiter)
		}
	}
}

func (r *mattermostStockRooms) set(id string, used int64) {
	limit := int64(400_000)
	percentage := used * 100 / limit
	room := conversation.Conversation{ID: id, SessionID: id + "-sandbox", Status: conversation.StatusActive, Participants: []conversation.Participant{
		{Role: conversation.Primary, State: conversation.AgentWorking, TurnID: "held-turn", TurnKind: "user", Generation: 1,
			Spec:   conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"},
			Stream: &conversation.StreamHealth{State: conversation.StreamAttached},
			Context: &execution.ClaudeContext{
				Model: "claude-opus-5-5", Used: used, Limit: &limit, Percentage: &percentage,
			}},
	}}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rooms[id] = room
	for waiter := range r.waiters[id] {
		close(waiter)
	}
	delete(r.waiters, id)
}

func TestMattermostStockRoomPresence(t *testing.T) {
	server := os.Getenv("PANDBOX_TEST_MATTERMOST_URL")
	if server == "" {
		t.Skip("stock Mattermost fixture is supplied by the API Docker job")
	}
	password := os.Getenv("PANDBOX_TEST_MATTERMOST_PASSWORD")
	mongo, err := url.Parse(os.Getenv("MONGO_TEST_URI"))
	if err != nil || mongo.Host == "" || password == "" {
		t.Fatal("stock proof requires a seeded Mattermost and the job's isolated MongoDB")
	}
	mongo.Path = fmt.Sprintf("/pandbox_stock_mattermost_%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	stock := stockMattermost{t: t, ctx: ctx, server: strings.TrimRight(server, "/"), client: http.Client{Timeout: 4 * time.Second}}
	admin := stock.login("fixtureadmin", password)
	owner := stock.login("fixtureowner", password)
	member := stock.login("fixturemember", password)
	runID := strconv.FormatInt(time.Now().UnixNano(), 36)
	username := "fixturepandbox" + runID
	bot := stock.bot(admin, username)
	team := stock.team(admin, "fixture1539"+runID, owner, member, bot)
	allowed := stock.channel(admin, team, "header-allowed", owner, member, bot)
	denied := stock.channel(admin, team, "header-denied", owner, member, bot)
	commandChannel := stock.channel(admin, team, "text-commands", owner, member, bot)
	unlinked := stock.channel(admin, team, "new-wizard", owner, member, bot)
	stock.headerPermissions(admin, bot, allowed, commandChannel)
	stock.request(http.MethodPut, "/channels/"+denied+"/patch", bot.token, map[string]string{"header": "Unexpected"}, nil, 403)

	wsURL, err := url.Parse(stock.server)
	if err != nil {
		t.Fatal(err)
	}
	wsURL.Scheme, wsURL.Path = "ws", "/api/v4/websocket"
	socket, _, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + member.token}}})
	if err != nil {
		t.Fatal("second Mattermost client could not connect")
	}
	defer socket.CloseNow()
	var hello struct {
		Event string
		Data  struct {
			Version string `json:"server_version"`
		}
	}
	if err := wsjson.Read(ctx, socket, &hello); err != nil || hello.Event != "hello" {
		t.Fatal("second Mattermost client did not receive a WebSocket greeting")
	}
	if hello.Data.Version != "12.1.0" && !strings.HasPrefix(hello.Data.Version, "12.1.0.") {
		t.Fatalf("stock fixture reported an unexpected server version: %q", hello.Data.Version)
	}

	store, err := mongodb.Open(ctx, mongo.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := store.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	vaultKey, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, vaultKey)
	if err != nil {
		t.Fatal(err)
	}
	proxy, callbacks := stockCallbackProxy(t, stock.server)
	callbackHost := os.Getenv("PANDBOX_TEST_MATTERMOST_CALLBACK_HOST")
	if callbackHost == "" {
		callbackHost = "127.0.0.1"
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	callbackURL := "http://" + net.JoinHostPort(callbackHost, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	config := credentials.MattermostConfig{ServerURL: proxy.URL, PublicURL: callbackURL, BotID: bot.id,
		BotUsername: username, BotToken: bot.token, BoundUserID: owner.id, ChannelHeaderMode: credentials.ChannelHeaderOff}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(ctx, auth.OwnerID, credentials.MattermostKind, credentials.MattermostName, encoded); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(proxy.URL))
	conversations := &mattermostStockRooms{rooms: make(map[string]conversation.Conversation), waiters: make(map[string]map[chan struct{}]struct{})}
	for channel, id := range map[string]string{allowed: "allowed-room", denied: "denied-room"} {
		conversations.set(id, 100000)
		if err := store.InsertMattermostLink(ctx, mattermost.Link{Instance: hex.EncodeToString(digest[:]), ChannelID: channel, ConversationID: id}); err != nil {
			t.Fatal(err)
		}
	}
	commandLink := mattermost.Link{Instance: hex.EncodeToString(digest[:]), ChannelID: commandChannel, ConversationID: "command-room"}
	var inputBoundary stockCommandPost
	stock.request(http.MethodPost, "/posts", bot.token, map[string]string{
		"channel_id": commandChannel, "message": "Fixture input boundary",
	}, &inputBoundary, 201)
	if err := seedStockCommandRoom(ctx, store, conversations, commandLink, inputBoundary); err != nil {
		t.Fatal(err)
	}
	commands := stockRoomCommands{mattermostStockRooms: conversations, inputs: make(chan conversation.SendRequest, 16),
		cancels: make(chan conversation.OperationRequestInput, 2), selections: make(chan conversation.SelectionChangeRequest, 2),
		messenger: make(chan session.MessengerMode, 2), messengerRelease: make(chan struct{})}
	closer := stockCommandClose{operation: terminal.CloseOperation{
		ID: "close-room", OwnerID: auth.OwnerID, SessionID: "command-sandbox", State: terminal.CloseQuestion,
		Question: storedMattermostCloseQuestion,
		Report:   &session.CloseReport{ModifiedFiles: []string{"tracked.txt"}},
		Answers:  []terminal.CloseAnswer{terminal.AnswerKeep, terminal.AnswerDelete, terminal.AnswerDeleteAndRemember},
	}, answers: make(chan terminal.CloseAnswer, 1)}
	profiles := stockWizardProfiles{started: make(chan struct{}, 2), release: make(chan struct{})}
	var adapterLogs bytes.Buffer
	sandboxes := seedStockPicker(t, ctx, store)
	adapter := mattermost.New(mattermost.Dependencies{Credentials: vault, Links: store, Conversations: commands,
		Connections: &chatintegrations.RoomConnections{Store: store, Sandboxes: sandboxes},
		Profiles:    profiles, Sandboxes: sandboxes, Closer: closer, CloseOps: closer, PublicOrigin: callbackURL,
		Logger: slog.New(slog.NewTextHandler(&adapterLogs, nil))})
	mux := http.NewServeMux()
	api := mattermostAPI{service: adapter}
	mux.HandleFunc("POST /api/v1/integrations/mattermost/action", api.action)
	callback := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	go func() { _ = callback.Serve(listener) }()
	t.Cleanup(func() { _ = callback.Close() })
	adapterDone := make(chan struct{})
	go func() {
		defer close(adapterDone)
		adapter.Run(ctx, auth.OwnerID)
	}()
	defer func() {
		cancel()
		<-adapterDone
		if writes := callbacks.ccSessionPatches.Load(); writes != 0 {
			t.Errorf("adapter sent %d unsupported cc_session writes to stock Mattermost", writes)
		}
		if strings.Contains(adapterLogs.String(), "Mattermost channel indicator could not be") {
			t.Error("adapter warned about the unsupported stock channel indicator")
		}
	}()
	awaitTyping := func(t *testing.T) {
		t.Helper()
		observed := make(map[string]bool)
		readCtx, stop := context.WithTimeout(ctx, 12*time.Second)
		defer stop()
		for !observed[allowed] || !observed[denied] {
			var event struct {
				Event     string
				Data      map[string]any
				Broadcast struct {
					ChannelID string `json:"channel_id"`
				}
			}
			if err := wsjson.Read(readCtx, socket, &event); err != nil {
				t.Fatalf("second client did not observe typing in both channels: %v", err)
			}
			parent, _ := event.Data["parent_id"].(string)
			if event.Event == "typing" && event.Data["user_id"] == bot.id && parent == "" {
				observed[event.Broadcast.ChannelID] = true
			}
		}
	}
	readHeader := func(id string) string {
		var channel struct{ Header string }
		stock.request(http.MethodGet, "/channels/"+id, member.token, nil, &channel, 200)
		return channel.Header
	}
	awaitHeader := func(channelID, want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if header := readHeader(channelID); header == want {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("stock header = %q, want %q", header, want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !t.Run("typing_without_cc_session", func(t *testing.T) {
		stock := stock
		stock.t = t
		var fields map[string]json.RawMessage
		stock.request(http.MethodGet, "/channels/"+allowed, bot.token, nil, &fields, http.StatusOK)
		if _, present := fields["cc_session"]; present {
			t.Fatal("stock Mattermost unexpectedly advertises cc_session")
		}
		// This control bypasses the adapter and confirms how stock handles
		// unsupported writes. The proxy independently counts adapter writes.
		var response struct {
			ID string `json:"id"`
		}
		stock.request(http.MethodPut, "/channels/"+unlinked+"/patch", bot.token,
			map[string]any{"cc_session": map[string]bool{"active": false}}, &response, http.StatusBadRequest)
		if response.ID != "api.channel.patch_update_channel.no_changes.app_error" {
			t.Fatalf("stock returned %q for a cc_session-only patch", response.ID)
		}
		awaitTyping(t)
		if writes := callbacks.ccSessionPatches.Load(); writes != 0 {
			t.Fatalf("typing fallback sent %d unsupported writes", writes)
		}
	}) {
		return
	}
	awaitHeader(allowed, "Manual header")

	full := credentials.ChannelHeaderFull
	settings, err := adapter.Configure(ctx, auth.OwnerID, mattermost.SettingsInput{ServerURL: proxy.URL, ChannelHeaderMode: &full})
	if err != nil || settings.ChannelHeaderMode != full {
		t.Fatalf("could not set stock header mode: %v", err)
	}
	const technical = "Opus 5.5 · Max"
	const sandbox = " · himalia"
	awaitHeader(allowed, technical+" · 25% · 100k / 400k"+sandbox)
	conversations.set("allowed-room", 120000)
	awaitHeader(allowed, technical+" · 30% · 120k / 400k"+sandbox)
	awaitTyping(t)
	if header := readHeader(denied); header != "Manual header" {
		t.Fatalf("stock bot changed a restricted header: %q", header)
	}
	var posts struct {
		Posts map[string]struct{ Type string }
	}
	stock.request(http.MethodGet, "/channels/"+allowed+"/posts", member.token, nil, &posts, 200)
	for _, post := range posts.Posts {
		if post.Type == "system_header_change" {
			t.Log("PANDBOX_MATTERMOST_STOCK_PASS version=12.1.0 observer=second-client typing=allowed,restricted header=off,full,updated,restricted stock_system_message=true")
			awaitHeader(commandChannel, "Primary Opus 5.5 · High | Peer GPT-6.1 Sol · Low · himalia")
			t.Run("text_commands", func(t *testing.T) {
				proveStockMattermostCommands(t, stock, store, adapter, commands, closer, owner, bot, commandLink, unlinked, callbacks, profiles)
			})
			awaitHeader(commandChannel, "")
			return
		}
	}
	t.Fatal("stock server did not emit its ordinary header-change system post")
}
