package mattermost

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type mattermostConnections struct {
	*createdRoomLinks
	sandbox         session.Record
	previous        conversation.Conversation
	previousSandbox session.Record
	remote          chatintegrations.ChatLink
	afterInsert     func() error
}

func (s mattermostConnections) List(context.Context, string) ([]session.Record, error) {
	return []session.Record{s.sandbox}, nil
}

func (s mattermostConnections) Get(_ context.Context, _, id string) (session.Record, error) {
	if id != "" && id == s.previousSandbox.ID {
		return s.previousSandbox, nil
	}
	return s.sandbox, nil
}

func (s mattermostConnections) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (s mattermostConnections) OpenConversationIDOn(context.Context, string, string) (string, error) {
	return s.accepted.ID, nil
}

func (s mattermostConnections) ConversationByID(_ context.Context, id string) (conversation.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != "" && id == s.previous.ID {
		return s.previous.Clone(), nil
	}
	if id != s.accepted.ID {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	return s.accepted.Clone(), nil
}

func (s mattermostConnections) ChatLinksForConversations(_ context.Context, ids []string) ([]chatintegrations.ChatLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var links []chatintegrations.ChatLink
	if s.link != (Link{}) && slices.Contains(ids, s.link.ConversationID) {
		links = append(links, chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: s.link.Instance, ChatID: s.link.ChannelID,
			ConversationID: s.link.ConversationID, Generation: s.cursor.Generation})
	}
	if s.remote != (chatintegrations.ChatLink{}) && slices.Contains(ids, s.remote.ConversationID) {
		links = append(links, s.remote)
	}
	return links, nil
}

type unavailableTelegram struct{}

func (unavailableTelegram) ReserveChatDetach(context.Context, string, chatintegrations.ChatLink) (chatintegrations.ChatDetach, func(), error) {
	return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectOldChat
}

func TestMattermostRendersPickerAndTakeoverRefusal(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	current := conversation.Conversation{ID: "running", OwnerID: w.owner, SessionID: "sandbox", Status: conversation.StatusActive,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}}}}
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: current}, sandbox: session.Record{
		ID: current.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
		DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}, RepositoryPath: "team/project"},
		remote: chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "group", ConversationID: current.ID, Generation: "prior-link"}}
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store, Telegram: unavailableTelegram{}}
	w.onPost(r, post{ID: "show-picker", ChannelID: r.id, UserID: w.boundUser(), Message: "connect"})
	f.mu.Lock()
	row := f.groups[0]
	f.mu.Unlock()
	if !strings.Contains(row.Text, "himalia · team/project · Solo") || !strings.Contains(row.Text, "Connected to Telegram") {
		t.Fatalf("wrong picker row: %q", row.Text)
	}
	t.Logf("Mattermost picker title %q; row %q; button %q", f.messages()[0], row.Text, row.Actions[0].Name)
	pressRoomButton(t, w, r, "Connect to himalia")
	f.mu.Lock()
	confirm := f.card
	f.mu.Unlock()
	want := "Connect to himalia?\n\nThis session is connected to another chat in Telegram. Connecting here disconnects that chat."
	if confirm.Text != want || len(confirm.Actions) != 2 {
		t.Fatalf("takeover confirmation = %+v", confirm)
	}
	t.Logf("Mattermost takeover text %q; buttons %q", confirm.Text, []string{confirm.Actions[0].Name, confirm.Actions[1].Name})
	pressRoomButton(t, w, r, "Continue")
	f.mu.Lock()
	refusal := f.card.Text
	f.mu.Unlock()
	if !strings.HasPrefix(refusal, chatintegrations.ConnectFailure(chatintegrations.ErrConnectOldChat)) {
		t.Fatalf("unexpected refusal: %q", refusal)
	}
	t.Logf("Mattermost refusal %q", refusal)
}

func (s mattermostConnections) InsertMattermostConnectedLink(ctx context.Context, link Link, seq uint64, pos InputPosition) (string, error) {
	err := s.InsertMattermostCreatedLink(ctx, link, seq, pos)
	if err == nil && s.afterInsert != nil {
		err = s.afterInsert()
	}
	return "created-generation", err
}

func (mattermostConnections) HoldSessionForConversation(context.Context, string, string) (func(), bool, error) {
	return func() {}, false, nil
}

func (mattermostConnections) HoldSessionForChatUnlink(context.Context, string, string) (func(), error) {
	return func() {}, nil
}

func TestMattermostConnectFromCatchupAndTakeoverDetach(t *testing.T) {
	t.Run("original channel", func(t *testing.T) { checkMattermostConnect(t, "channel") })
	t.Run("different channel", func(t *testing.T) { checkMattermostConnect(t, "other-channel") })
}

func TestMattermostNewRetiresOriginOfRoomLinkedElsewhere(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	accepted := conversation.Conversation{ID: "linked-elsewhere", OwnerID: w.owner, SessionID: "sandbox", Status: conversation.StatusActive,
		MattermostOrigin: &conversation.MattermostOrigin{MattermostBinding: w.creationBinding(), ChannelID: r.id}}
	remote := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "group",
		ConversationID: accepted.ID, Generation: "remote-generation"}
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: accepted}, remote: remote}
	source := &acceptedCreationFixture{Conversations: f, links: store.createdRoomLinks}
	w.service.deps.Links, w.service.deps.Conversations = store, source
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Fence: store, RetireOrigin: source.RetireMattermostOrigin}

	openRoomWizard(t, w, r)
	room, err := store.ConversationByID(t.Context(), accepted.ID)
	if err != nil || room.MattermostOrigin != nil || room.Status != conversation.StatusActive {
		t.Fatalf("recovery did not retire only the accepted origin: %+v, %v", room, err)
	}
	links, err := store.ChatLinksForConversations(t.Context(), []string{accepted.ID})
	if err != nil || len(links) != 1 || links[0] != remote || source.calls != 0 {
		t.Fatalf("recovery changed the remote link or created a conversation: %+v, %v", links, err)
	}
}

func checkMattermostConnect(t *testing.T, originChannel string) {
	t.Helper()
	f, w, r := newRoomSettingsFixture(t, false)
	accepted := conversation.Conversation{ID: "attach-room", OwnerID: w.owner, SessionID: "sandbox",
		Status: conversation.StatusActive, EventSeq: 10, Unpublished: 2, Outbox: []conversation.Event{{Seq: 9}, {Seq: 10}},
		MattermostOrigin: &conversation.MattermostOrigin{MattermostBinding: w.creationBinding(), ChannelID: originChannel},
		Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentWorking, TurnID: "during-turn",
			Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}}}}
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: accepted}, sandbox: session.Record{
		ID: accepted.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
		DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}, RepositoryPath: "team/project"}}
	source := &restartConversations{Conversations: &acceptedCreationFixture{Conversations: f, links: store.createdRoomLinks},
		current: accepted.Clone(), wake: make(chan struct{})}
	w.service.deps.Links, w.service.deps.Conversations = store, source
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store, RetireOrigin: source.RetireMattermostOrigin}
	cmd := post{ID: "select-room", ChannelID: r.id, UserID: w.boundUser(), Message: "connect"}
	f.botMember.Store(false)
	w.readChannelInput(r, cmd, store)
	if r.interaction != nil {
		t.Fatal("picker showed repository data without bot membership")
	}
	f.botMember.Store(true)
	w.readChannelInput(r, cmd, store)
	action := roomButton(t, w, r, "Connect to himalia")
	other := action
	other.UserID = "foreign-human"
	if _, err := w.service.Action(other); !errors.Is(err, ErrActionForbidden) {
		t.Fatalf("foreign user selection = %v", err)
	}
	if result, err := w.service.Action(action); err != nil || result.EphemeralText != "" {
		t.Fatalf("select running room = %+v, %v", result, err)
	}
	r.mu.Lock()
	reader := r.output.Reader
	r.mu.Unlock()
	if reader == nil {
		t.Fatal("the new generation did not start its output reader")
	}
	link, err := w.link(t.Context(), r)
	if err != nil || link.ConversationID != accepted.ID {
		t.Fatalf("selected link = %+v, %v", link, err)
	}
	cp, err := store.MattermostCheckpoint(t.Context(), link)
	if err != nil || !cp.Seeded || cp.Seq != accepted.EventSeq {
		t.Fatalf("link checkpoint = %+v, %v", cp, err)
	}
	if pos, err := store.MattermostInputPosition(t.Context(), link, cp.Generation); err != nil || pos == nil || pos.PostID != "creation-boundary" {
		t.Fatalf("atomic input seed = %+v, %v", pos, err)
	}
	if originChannel != r.id {
		if room, _ := store.ConversationByID(t.Context(), accepted.ID); room.MattermostOrigin != nil {
			t.Fatal("connecting elsewhere retained the old channel's pending creation origin")
		}
		w.recoverCreatedRooms(t.Context())
		original := w.room(originChannel)
		w.onPost(original, post{ID: "original-channel-new", ChannelID: original.id, UserID: w.boundUser(), Message: "new"})
		original.mu.Lock()
		opened := original.wizard != nil
		original.mu.Unlock()
		if !opened {
			t.Fatal("the previous origin still blocked New while another channel was linked")
		}
		if saved, err := w.link(t.Context(), r); err != nil || saved != link {
			t.Fatalf("old channel discovery changed the new link: %+v, %v", saved, err)
		}
	}
	source.publish(9, "earlier text saved in outbox")
	source.publish(10, "earlier end of outbox")
	source.publish(11, "continuation of the running turn")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(strings.Join(f.messages(), "\n"), "continuation of the running turn") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	address := w.chatAddress(r)
	address.ConversationID, address.Generation = link.ConversationID, cp.Generation
	reserved, unlock, err := w.service.ReserveChatDetach(t.Context(), w.owner, address)
	if err != nil {
		t.Fatal(err)
	}
	err = reserved.Unlink(t.Context())
	if err == nil {
		reserved.Notice(t.Context())
	}
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	messages := strings.Join(f.messages(), "\n")
	if strings.Contains(messages, "earlier") || !strings.Contains(messages, "continuation of the running turn") ||
		strings.Count(messages, chatintegrations.ChatTakenOver) != 1 {
		t.Fatalf("delivered messages = %s", messages)
	}
	if room, _ := store.ConversationByID(t.Context(), accepted.ID); room.MattermostOrigin != nil || room.Status != conversation.StatusActive {
		t.Fatalf("detach changed the running room or retained its origin: %+v", room)
	}
	w.cancel()
	w.tasks.Wait()
	restarted := connectMembershipTestWorker(t, w.service, w.config.ServerURL)
	restarted.discover()
	restarted.onPost(restarted.room(r.id), post{ID: "open-new", ChannelID: r.id, UserID: restarted.boundUser(), Message: "new"})
	if _, err := restarted.link(t.Context(), restarted.room(r.id)); !errors.Is(err, ErrNoLink) {
		t.Fatalf("restart or new resurrected the link: %v", err)
	}
}

type waitingClose struct {
	Closer
	CloseOperations
	entered, transferDone chan struct{}
	called                bool
}

func (*waitingClose) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (c *waitingClose) CloseHeadlessAuthorized(ctx context.Context, _, _, _ string, authorize func(context.Context) error) (terminal.CloseOperation, error) {
	close(c.entered)
	<-c.transferDone
	if err := authorize(ctx); err != nil {
		return terminal.CloseOperation{}, err
	}
	c.called = true
	return terminal.CloseOperation{}, errRoomAccessDenied
}

func TestMattermostPriorityCloseLosesAuthorityAfterTransfer(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	closer := &waitingClose{entered: make(chan struct{}), transferDone: make(chan struct{})}
	w.service.deps.Closer, w.service.deps.CloseOps = closer, closer
	link, err := w.link(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := w.roomGeneration(t.Context(), r, link)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.closeRoom(r, commandTarget{post{ID: "close-before-transfer", ChannelID: r.id, UserID: w.boundUser()}, link, generation}, f.snapshot)
	}()
	select {
	case <-closer.entered:
	case <-time.After(2 * time.Second):
		close(closer.transferDone)
		t.Fatal("priority close did not reach the workspace authorization gate")
	}
	err = f.link.DeleteMattermostLink(t.Context(), link, generation)
	close(closer.transferDone)
	<-done
	if err != nil || closer.called {
		t.Fatalf("stale close retained authority after the link moved: detach=%v, close=%v", err, closer.called)
	}
}
