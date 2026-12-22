package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type telegramConnections struct {
	*testLinks
	sandbox         session.Record
	current         conversation.Conversation
	previous        conversation.Conversation
	previousSandbox session.Record
	remote          *chatintegrations.ChatLink
	afterInsert     func() error
}

func (s telegramConnections) List(context.Context, string) ([]session.Record, error) {
	if s.previous.ID != "" {
		return []session.Record{s.previousSandbox, s.sandbox}, nil
	}
	return []session.Record{s.sandbox}, nil
}
func (s telegramConnections) Get(_ context.Context, _, id string) (session.Record, error) {
	if id != "" && id == s.previousSandbox.ID {
		return s.previousSandbox, nil
	}
	return s.sandbox, nil
}

func (s telegramConnections) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (s telegramConnections) OpenConversationIDOn(_ context.Context, _, id string) (string, error) {
	if id != "" && id == s.previousSandbox.ID {
		return s.previous.ID, nil
	}
	return s.current.ID, nil
}

func (s telegramConnections) ConversationByID(_ context.Context, id string) (conversation.Conversation, error) {
	if id != "" && id == s.previous.ID {
		return s.previous, nil
	}
	return s.current, nil
}

func (s telegramConnections) TelegramLinks(context.Context, string, int64) ([]Link, error) {
	if s.link == (Link{}) {
		return nil, nil
	}
	return []Link{s.link}, nil
}

func (s telegramConnections) ChatLinksForConversations(_ context.Context, ids []string) ([]chatintegrations.ChatLink, error) {
	var result []chatintegrations.ChatLink
	if s.remote != nil && slices.Contains(ids, s.remote.ConversationID) {
		result = append(result, *s.remote)
	}
	if s.link != (Link{}) && slices.Contains(ids, s.link.ConversationID) {
		result = append(result, chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: idString(s.link.BotID), ChatID: idString(s.link.ChatID),
			ConversationID: s.link.ConversationID, Generation: *s.generation.Load()})
	}
	return result, nil
}

func (s telegramConnections) InsertTelegramConnectedLink(ctx context.Context, link Link, seq uint64) (string, error) {
	err := s.InsertTelegramLink(ctx, link, seq)
	if err == nil && s.afterInsert != nil {
		err = s.afterInsert()
	}
	return *s.generation.Load(), err
}

func (telegramConnections) HoldSessionForConversation(context.Context, string, string) (func(), bool, error) {
	return func() {}, false, nil
}

func (telegramConnections) HoldSessionForChatUnlink(context.Context, string, string) (func(), error) {
	return func() {}, nil
}

func TestTelegramNewRemainsAvailableAfterAnotherChatLinksTheRoom(t *testing.T) {
	f := setupChatFixture(t)
	w, r := f.worker, f.worker.room(testGroup)
	f.links.link = Link{}
	room := f.source.current.Clone()
	room.OwnerID, room.SessionID, room.Status = w.owner, "sandbox", conversation.StatusActive
	remote := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: "server", ChatID: "channel",
		ConversationID: room.ID, Generation: "remote-generation"}
	store := telegramConnections{testLinks: f.links, current: room, remote: &remote,
		sandbox: session.Record{DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}}
	w.service.deps.Sandboxes = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Fence: store}

	w.linkCreatedRoom(t.Context(), r, room)
	if len(f.posted) != 1 || f.posted[0].Text != "himalia was connected in another chat. Send /new to create another room." {
		t.Fatalf("unexpected wizard reply: %+v", f.posted)
	}
	if r.wizardBlocked != "" || r.wizard != nil || r.menu != nil || f.links.link != (Link{}) || remote.Generation != "remote-generation" {
		t.Fatal("another chat's link blocked New or changed the link")
	}
}

func TestTelegramConnectStreamsOnlyTheCurrentTurnTailAndCanDetach(t *testing.T) {
	event := func(seq uint64, text string) conversation.Event {
		return conversation.Event{Type: conversation.EventAgentText, Seq: seq, Role: conversation.Primary, TurnID: "during-turn", Data: map[string]any{"text": text}}
	}
	f := setupChatFixture(t, event(8, "earlier published text"), event(10, "earlier outbox text"), event(11, "continuation of the running turn"))
	w := f.worker
	r := w.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	f.links.link = Link{}
	f.links.generation.Store(nil)
	f.links.linkedAt = time.Unix(20, 0)
	f.source.current.OwnerID, f.source.current.SessionID, f.source.current.Status = w.owner, "sandbox", conversation.StatusActive
	f.source.current.Participants[0].State, f.source.current.Participants[0].TurnID = conversation.AgentWorking, "during-turn"
	stored := f.source.current.Clone()
	stored.EventSeq, stored.Unpublished, stored.Outbox = 10, 2, []conversation.Event{event(9, "older"), event(10, "older")}
	store := telegramConnections{testLinks: f.links, current: stored, sandbox: session.Record{
		ID: stored.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
		DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}, RepositoryPath: "team/project"}}
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	w.installUnlinkedGroupCommands(t.Context(), testOwner)
	assertGroupMenu(t, f, r.id, unlinkedOwnerCommands)
	m := message{ID: 101, Date: 21, Chat: chat{ID: r.id, Type: "group"}, From: &user{ID: testOwner}, Text: "/connect"}
	f.groupStatus = "left"
	if err := w.handleMessage(m, &roomInput{}); err != nil || r.form.menu != nil {
		t.Fatalf("picker opened without bot membership: %v", err)
	}
	f.groupStatus = "administrator"
	if err := w.handleMessage(m, &roomInput{}); err != nil || r.form.menu == nil {
		t.Fatalf("connect menu was not sent: %v", err)
	}
	var action string
	for data, option := range r.form.menu.choices {
		if option.label == "Connect to himalia" {
			action = data
		}
	}
	if action == "" || f.count("team/project", r.id) != 1 {
		t.Fatal("running sandbox is missing from the picker")
	}
	menuMessage := message{ID: r.form.menu.messageID, Date: 21, Chat: m.Chat}
	w.handleCallback(callbackQuery{ID: "foreign", From: user{ID: testOwner + 1}, Message: &menuMessage, Data: action})
	if f.links.link != (Link{}) {
		t.Fatal("another user selected a room")
	}
	w.handleCallback(callbackQuery{ID: "owner", From: user{ID: testOwner}, Message: &menuMessage, Data: action})
	if f.links.link.ConversationID != stored.ID {
		t.Fatalf("connection was not stored: %+v", f.links.link)
	}
	assertGroupMenu(t, f, r.id, telegramRoomCommands(false))
	deadline := time.Now().Add(5 * time.Second)
	for f.count("continuation of the running turn", r.id) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.count("earlier", r.id) != 0 || f.count("continuation of the running turn", r.id) != 1 {
		t.Fatal("the reader replayed earlier output or did not deliver the running turn tail exactly once")
	}
	old := m
	old.ID, old.Date, old.Text = 102, 19, "old input before the link"
	if err := w.handleMessage(old, &roomInput{}); err != nil || len(f.source.inputs) != 0 {
		t.Fatalf("old input was replayed: %+v, %v", f.source.inputs, err)
	}
	expected := w.chatAddress(r)
	expected.ConversationID, expected.Generation = stored.ID, *f.links.generation.Load()
	endpoint, release, err := w.service.ReserveChatDetach(t.Context(), w.owner, expected)
	if err != nil {
		t.Fatal(err)
	}
	err = endpoint.Unlink(t.Context())
	if err == nil {
		endpoint.Notice(t.Context())
	}
	release()
	if err != nil || f.count(chatintegrations.ChatTakenOver, r.id) != 1 {
		t.Fatalf("detach did not notify the old chat: %v", err)
	}
	assertGroupMenu(t, f, r.id, unlinkedOwnerCommands)
	w.discover()
	if f.links.link != (Link{}) || r.output.Reader != nil || r.presence != nil || store.current.Status != conversation.StatusActive {
		t.Fatalf("detach did not preserve a live unlinked sandbox: link=%+v status=%s", f.links.link, store.current.Status)
	}
	w.service.newClient = func(string) client { return w.client }
	w.service.clearBoundCommands(t.Context(), w.owner, credentials.TelegramConfig{BotID: testBot, BotToken: botToken, BoundUserID: testOwner})
	assertGroupMenu(t, f, r.id, nil)
}

func TestTelegramUnlinkedConnectCommandMenu(t *testing.T) {
	if names := unlinkedOwnerCommands; !slices.Equal(names, []botCommand{{"new", "Set up a room"}, {"connect", "Connect to a running sandbox"}}) {
		t.Fatalf("unlinked commands = %+v", names)
	}
}

func TestTelegramDisconnectCommandKeepsTheConversationRunning(t *testing.T) {
	f := setupChatFixture(t)
	w := f.worker
	r := w.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	room := f.source.current.Clone()
	room.OwnerID, room.SessionID, room.Status = w.owner, "sandbox", conversation.StatusActive
	store := telegramConnections{testLinks: f.links, current: room}
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Fence: store}
	f.links.linkedAt = time.Unix(20, 0)
	w.installUnlinkedGroupCommands(t.Context(), testOwner)
	w.installLinkCommands(t.Context(), f.links.link, false)
	cmd := message{ID: 10, Date: 19, Chat: chat{ID: r.id, Type: "group"}, From: &user{ID: testOwner}, Text: "/disconnect"}
	if err := w.handleMessage(cmd, &roomInput{}); err != nil || f.links.link == (Link{}) {
		t.Fatalf("a message from before the link detached it: %v", err)
	}
	cmd.ID, cmd.Date = 11, 21
	if err := w.handleMessage(cmd, &roomInput{}); err != nil || f.links.link != (Link{}) || store.current.Status != conversation.StatusActive ||
		f.count("Chat disconnected. The session is still running.", r.id) != 1 {
		t.Fatalf("disconnect did not leave an active unlinked conversation: %v", err)
	}
	assertGroupMenu(t, f, r.id, unlinkedOwnerCommands)
}

func TestTelegramDisconnectRepairsDuplicateChatLinks(t *testing.T) {
	f := setupChatFixture(t)
	w, r := f.worker, f.worker.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	room := f.source.current.Clone()
	room.OwnerID, room.SessionID, room.Status = w.owner, "sandbox", conversation.StatusActive
	remote := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: "server", ChatID: "channel",
		ConversationID: room.ID, Generation: "mattermost-generation"}
	store := telegramConnections{testLinks: f.links, current: room, remote: &remote,
		sandbox: session.Record{ID: room.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless,
			Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}}
	w.service.deps.Links = store
	connections := &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	w.service.deps.Connections = connections
	if _, err := connections.Picker(t.Context(), w.owner); !errors.Is(err, chatintegrations.ErrConnectRoomChanged) {
		t.Fatalf("picker accepted the duplicate links: %v", err)
	}

	cmd := message{ID: 10, Date: 21, Chat: chat{ID: r.id, Type: chatGroup}, From: &user{ID: testOwner}, Text: "/disconnect"}
	if err := w.handleMessage(cmd, &roomInput{}); err != nil {
		t.Fatal(err)
	}
	links, err := store.ChatLinksForConversations(t.Context(), []string{room.ID})
	if err != nil || !slices.Equal(links, []chatintegrations.ChatLink{remote}) {
		t.Fatalf("disconnect changed the other provider's link: %+v, %v", links, err)
	}
	if f.count(chatintegrations.ChatDisconnected, r.id) != 1 {
		t.Fatal("the receiving chat did not get the disconnect reply")
	}
	cmd.ID, cmd.Text = 11, "/connect"
	if err := w.handleMessage(cmd, &roomInput{}); err != nil {
		t.Fatal(err)
	}
	f.postsMu.Lock()
	picker := f.posted[len(f.posted)-1]
	f.postsMu.Unlock()
	if !strings.Contains(picker.Text, "Connected to Mattermost") || picker.Keyboard == nil ||
		!slices.Equal(connectButtonLabels(picker.Keyboard), []string{"Connect to himalia"}) {
		t.Fatalf("picker did not show the remaining provider: %+v", picker)
	}
}

func assertGroupMenu(t *testing.T, f *chatFixture, chatID int64, want []botCommand) {
	t.Helper()
	scope, _ := ownerCommandScope(chatID, testOwner)
	menus := make(map[botCommandScope][]botCommand)
	f.postsMu.Lock()
	defer f.postsMu.Unlock()
	for _, write := range f.commandWrites {
		if write.method == "deleteMyCommands" {
			delete(menus, write.Scope)
		} else {
			menus[write.Scope] = write.Commands
		}
	}
	got, scoped := menus[scope]
	if !scoped {
		got = menus[botCommandScope{Type: "all_group_chats"}]
	}
	if !slices.Equal(got, want) {
		t.Fatalf("effective group commands = %+v, want %+v", got, want)
	}
}
