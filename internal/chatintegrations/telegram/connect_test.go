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
	listErr         error
}

func (s telegramConnections) List(context.Context, string) ([]session.Record, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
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
	if !slices.Contains(telegramRoomCommands(false), botCommand{"connect", "Switch to a running sandbox, by name or from a list"}) {
		t.Fatal("missing switch command")
	}
	if names := unlinkedOwnerCommands; !slices.Equal(names, []botCommand{{"new", "Set up a room"}, {"connect", "Connect to a running sandbox, by name or from a list"}}) {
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
	store := telegramConnections{testLinks: f.links, current: room, sandbox: session.Record{ID: room.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady}}
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	f.links.linkedAt = time.Unix(20, 0)
	w.installUnlinkedGroupCommands(t.Context(), testOwner)
	w.installLinkCommands(t.Context(), f.links.link, false)
	cmd := message{ID: 10, Date: 19, Chat: chat{ID: r.id, Type: "group"}, From: &user{ID: testOwner}, Text: "/disconnect"}
	if err := w.handleMessage(cmd, &roomInput{}); err != nil || f.links.link == (Link{}) {
		t.Fatalf("a message from before the link detached it: %v", err)
	}
	cmd.ID, cmd.Date = 11, 21
	if err := w.handleMessage(cmd, &roomInput{}); err != nil || f.links.link != (Link{}) || store.current.Status != conversation.StatusActive ||
		f.count(chatintegrations.ChatDisconnected, r.id) != 1 {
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

func (s telegramConnections) OpenChatConversations(context.Context, string, []string) ([]conversation.Conversation, error) {
	return []conversation.Conversation{s.previous, s.current}, nil
}
func (s telegramConnections) ChatProfileNames(context.Context, string, []string) (map[string]string, error) {
	return nil, nil
}

type closedTelegram struct {
	telegramConnections
	closes []terminal.CloseOperation
}

func (s *closedTelegram) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return s.closes, nil
}

func telegramAfterClose(t *testing.T) (*chatFixture, *room, *closedTelegram) {
	t.Helper()
	f := setupChatFixture(t)
	w, r := f.worker, f.worker.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	room := f.source.current.Clone()
	room.OwnerID, room.SessionID, room.EventSeq = w.owner, "sandbox", 7
	room.Status, room.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
	f.links.seq.Store(room.EventSeq)
	f.links.linkedAt = time.Unix(20, 0)
	store := &closedTelegram{telegramConnections: telegramConnections{testLinks: f.links, current: room,
		sandbox: session.Record{ID: room.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateDeleted}}}
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	return f, r, store
}

// discoverDrained runs the discovery pass that finds the finished reader.
// The first pass starts the reader when the worker has just started.
func discoverDrained(t *testing.T, w *worker, r *room) {
	t.Helper()
	w.discover()
	r.mu.Lock()
	reader := r.output.Reader
	r.mu.Unlock()
	if reader == nil {
		return // already detached
	}
	select {
	case <-reader.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader of the finished room did not stop")
	}
	w.discover()
}

func TestTelegramWebDeletionDetachesChatWithoutCommand(t *testing.T) {
	f, r, store := telegramAfterClose(t)
	w, linked := f.worker, f.links.link
	var changed []string
	w.service.deps.ConversationChanged = func(_, sessionID string) { changed = append(changed, sessionID) }
	// The conversation stops before the web close finishes deleting.
	store.sandbox.Status = session.StateDeleting
	store.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: store.current.SessionID, State: terminal.CloseDeleting}}
	discoverDrained(t, w, r)
	if f.links.link != linked {
		t.Fatalf("a pending close lost its link: %+v", f.links.link)
	}
	f.postsMu.Lock()
	posts, edits := len(f.posted), len(f.edits)
	f.postsMu.Unlock()
	store.sandbox.Status = session.StateDeleted
	store.closes[0].State = terminal.CloseDeleted
	w.discover()
	if f.links.link != (Link{}) || r.output.Reader != nil || !slices.Equal(changed, []string{store.current.SessionID}) {
		t.Fatalf("web deletion kept the chat connected: link=%+v changed=%v", f.links.link, changed)
	}
	f.postsMu.Lock()
	defer f.postsMu.Unlock()
	if len(f.posted) != posts || len(f.edits) != edits {
		t.Fatalf("automatic detach wrote to the chat: %+v %+v", f.posted, f.edits)
	}
}

func TestTelegramRestartDetachesDeliveredClosedRoom(t *testing.T) {
	f, r, _ := telegramAfterClose(t)
	discoverDrained(t, f.worker, r)
	if f.links.link != (Link{}) || f.count(chatintegrations.ChatDisconnected, r.id) != 0 {
		t.Fatalf("restart kept the closed room or announced its detach: %+v", f.links.link)
	}
}

func TestTelegramWebOnlyFileDoesNotHoldAClosedRoom(t *testing.T) {
	f, r, store := telegramAfterClose(t)
	f.source.current = store.current
	f.source.events = []conversation.Event{{Seq: store.current.EventSeq, Type: conversation.EventAgentFileExport, Role: conversation.Primary,
		Data: map[string]any{"name": "report.txt", "size": int64(4)}, FileExport: &conversation.FileExportRef{SessionID: store.current.SessionID}}}
	f.links.seq.Store(store.current.EventSeq - 1)
	discoverDrained(t, f.worker, r)
	if f.links.link != (Link{}) || f.links.seq.Load() != store.current.EventSeq || f.count("Shared a file.", r.id) != 0 {
		t.Fatalf("a web-only file kept the closed room: link=%+v checkpoint=%d", f.links.link, f.links.seq.Load())
	}
}

func TestTelegramDiscoveryKeepsUnfinishedRoom(t *testing.T) {
	for _, scenario := range []string{"live", "final event undelivered", "close question", "sandbox kept", "access lost"} {
		t.Run(scenario, func(t *testing.T) {
			f, r, store := telegramAfterClose(t)
			linked := f.links.link
			switch scenario {
			case "live":
				store.sandbox.Status = session.StateReady
				store.current.Status, store.current.StatusReason = conversation.StatusActive, ""
			case "final event undelivered":
				f.links.seq.Store(store.current.EventSeq - 1)
			case "close question":
				store.closes = []terminal.CloseOperation{{OwnerID: f.worker.owner, SessionID: store.current.SessionID, State: terminal.CloseQuestion}}
			case "sandbox kept":
				store.sandbox.Status = session.StateReady
				store.current.StatusReason = "user_stopped"
			case "access lost":
				f.ownerStatus = "left"
			}
			discoverDrained(t, f.worker, r)
			if f.links.link != linked {
				t.Fatalf("discovery detached the room: %+v", f.links.link)
			}
		})
	}
}

func TestTelegramNewAfterSandboxClosed(t *testing.T) {
	f, r, _ := telegramAfterClose(t)
	if err := f.worker.handleMessage(telegramCommand(1, time.Unix(19, 0), "/new"), &roomInput{}); err != nil || f.links.link == (Link{}) || r.wizard != nil {
		t.Fatalf("a command from before the link detached the room: %v", err)
	}
	if err := f.worker.handleMessage(telegramCommand(2, time.Unix(21, 0), "/new"), &roomInput{}); err != nil {
		t.Fatal(err)
	}
	if f.links.link != (Link{}) || r.wizard == nil || f.count("/disconnect", r.id) != 0 || f.count(chatintegrations.ChatDisconnected, r.id) != 0 {
		t.Fatalf("new did not replace the closed room: link=%+v posts=%+v", f.links.link, f.posted)
	}
}

func TestTelegramCommandsExplainUnfinishedClose(t *testing.T) {
	for _, command := range []string{"/new", "/disconnect"} {
		t.Run(command, func(t *testing.T) {
			f, r, store := telegramAfterClose(t)
			linked := f.links.link
			store.closes = []terminal.CloseOperation{{OwnerID: f.worker.owner, SessionID: store.current.SessionID, State: terminal.CloseDeleting}}
			if err := f.worker.handleMessage(telegramCommand(1, time.Unix(21, 0), command), &roomInput{}); err != nil {
				t.Fatal(err)
			}
			if f.links.link != linked || r.wizard != nil || len(f.posted) != 1 ||
				f.posted[0].Text != chatintegrations.ConnectFailure(chatintegrations.ErrLinkFinishing) {
				t.Fatalf("refusal: link=%+v posts=%+v", f.links.link, f.posted)
			}
		})
	}
}

func namedConnectFixture(t *testing.T, linked bool) (*chatFixture, *telegramConnections) {
	t.Helper()
	f := setupChatFixture(t)
	w := f.worker
	w.botPacer = delivery.NewPacer(0, nil)
	w.room(testGroup).pacer = delivery.NewPacer(0, nil)
	w.config.Username = "Pandbox_Bot"
	w.startedAt = time.Unix(20, 0)
	previous := f.source.current.Clone()
	previous.OwnerID, previous.SessionID, previous.Status = w.owner, "prior", conversation.StatusActive
	next := previous.Clone()
	next.ID, next.SessionID = "target", "next"
	sandbox := func(id, name string) session.Record {
		return session.Record{ID: id, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: name}}
	}
	store := &telegramConnections{testLinks: f.links, current: next, previous: previous, sandbox: sandbox(next.SessionID, "london"), previousSandbox: sandbox(previous.SessionID, "paris")}
	if !linked {
		f.links.link = Link{}
		f.links.generation.Store(nil)
	}
	w.service.deps.Links = store
	w.service.deps.Conversations = telegramSwitchSource{Conversations: f.source, rooms: *store}
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	return f, store
}

func TestTelegramConnectByName(t *testing.T) {
	const missing = "No sandbox with that name is available to connect."
	for _, tc := range []struct {
		name, text string
		linked     bool
		date       int64
		want       string
	}{
		{"unlinked", " Connect LoNDoN ", false, 21, "Connected to london."},
		{"addressed", "/connect@pandbox_bot London", false, 21, "Connected to london."},
		{"switch", "connect london", true, 21, "This chat will disconnect from paris."},
		{"here", "connect PARIS", true, 21, "This chat is already connected to paris."},
		{"takeover", "connect london", false, 21, "connected to another chat in Mattermost"},
		{"unlinked missing", "connect redis", false, 21, missing},
		{"unlinked slash", "/connect redis", false, 21, missing},
		{"linked slash", "/connect redis", true, 21, missing},
		{"ordinary input", "connect redis", true, 21, ""},
		{"partial name", "connect lond", true, 21, ""},
		{"two words", "connect london please", true, 21, ""},
		{"replayed after disconnect", "connect london", false, 20, "Choose a running sandbox"},
		{"replayed switch", "/connect london", true, 19, "Choose a running sandbox"},
		{"replayed input", "connect redis", true, 20, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, store := namedConnectFixture(t, tc.linked)
			w, r := f.worker, f.worker.room(testGroup)
			if tc.name == "takeover" {
				store.remote = &chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: "server", ChatID: "other", ConversationID: store.current.ID, Generation: "remote"}
			}
			before := store.link
			m := telegramCommand(1, time.Unix(tc.date, 0), tc.text)
			if err := w.handleMessage(m, &roomInput{}); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(f.source.inputs) != 1 || f.source.inputs[0].Text != tc.text || store.link != before {
					t.Fatalf("ordinary input: %+v", f.source.inputs)
				}
				return
			}
			if f.count(tc.want, r.id) != 1 || len(f.source.inputs) != 0 {
				t.Fatalf("expected %q, got %q", tc.want, r.form.card.text)
			}
			if tc.want == "Connected to london." {
				if store.link.ConversationID != store.current.ID {
					t.Fatal(store.link)
				}
				return
			}
			if store.link != before {
				t.Fatal("changed link without confirmation")
			}
			switch tc.want {
			case missing:
				if !strings.HasPrefix(r.form.card.text, missing+"\n\nChoose a running sandbox") || strings.Contains(r.form.card.text, "redis") {
					t.Fatal(r.form.card.text)
				}
				fallthrough
			case "Choose a running sandbox":
				telegramConnectTap(t, r, m.Chat, "Connect to london")
			default:
				if tc.name == "switch" || tc.name == "takeover" {
					telegramConnectTap(t, r, m.Chat, "Continue")
					telegramConnectTap(t, r, m.Chat, "Cancel")
				}
			}
		})
	}
}

func TestTelegramNamedConnectRetryKeepsInputAndMenu(t *testing.T) {
	f, store := namedConnectFixture(t, true)
	w, r := f.worker, f.worker.room(testGroup)
	w.openConnect(t.Context(), r, testOwner)
	menu := r.form.menu
	store.listErr = errors.New("picker unavailable")
	m := telegramCommand(1, time.Unix(21, 0), "connect redis")
	input := &roomInput{}
	if err := w.handleMessage(m, input); err != store.listErr || menu == nil || r.form.menu != menu || input.link != (Link{}) || len(f.source.inputs) != 0 {
		t.Fatalf("failed read consumed input or controls: %v", err)
	}
	store.listErr = nil
	if err := w.handleMessage(m, input); err != nil || len(f.source.inputs) != 1 || f.source.inputs[0].Text != m.Text || r.form.menu != menu {
		t.Fatalf("retry: %v, sent=%+v", err, f.source.inputs)
	}
}

func TestTelegramNamedConnectExplicitFailure(t *testing.T) {
	f, store := namedConnectFixture(t, true)
	w, r := f.worker, f.worker.room(testGroup)
	store.listErr = errors.New("picker unavailable")
	m := telegramCommand(1, time.Unix(21, 0), "/connect redis")
	if err := w.handleMessage(m, &roomInput{}); err != nil || f.count(chatintegrations.ConnectFailure(store.listErr), r.id) != 1 {
		t.Fatalf("explicit failure: %v", err)
	}
}
