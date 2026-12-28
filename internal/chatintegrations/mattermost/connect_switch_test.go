package mattermost

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestMattermostDisconnectRepairsDuplicateChatLinks(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	room := f.snapshot.Clone()
	room.OwnerID = w.owner
	remote := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "group",
		ConversationID: room.ID, Generation: "telegram-generation"}
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: room}, remote: remote,
		sandbox: session.Record{ID: room.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless,
			Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}}
	if err := store.InsertMattermostLinkAt(t.Context(), f.link.link, room.EventSeq); err != nil {
		t.Fatal(err)
	}
	store.input = &InputPosition{CreateAt: 10, PostID: "creation-boundary", After: "creation-boundary"}
	f.channelInput = post{ID: "disconnect-duplicate", CreateAt: 11, ChannelID: r.id, UserID: w.boundUser(), Message: "disconnect"}
	w.service.deps.Links = store
	connections := &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	w.service.deps.Connections = connections
	if _, err := connections.Picker(t.Context(), w.owner); !errors.Is(err, chatintegrations.ErrConnectRoomChanged) {
		t.Fatalf("picker accepted the duplicate links: %v", err)
	}

	w.readChannelInput(r, f.channelInput, store)
	if store.input == nil || store.input.PostID != f.channelInput.ID {
		t.Fatal("disconnect did not settle the inbound checkpoint before detaching")
	}
	links, err := store.ChatLinksForConversations(t.Context(), []string{room.ID})
	if err != nil || !slices.Equal(links, []chatintegrations.ChatLink{remote}) {
		t.Fatalf("disconnect changed the other provider's link: %+v, %v", links, err)
	}
	if !slices.Contains(f.messages(), chatintegrations.ChatDisconnected) {
		t.Fatal("the receiving channel did not get the disconnect reply")
	}
	postRoomCommand(w, r, "connect-after-disconnect", "", "connect")
	_ = roomButton(t, w, r, "himalia")
	f.mu.Lock()
	row := f.groups[0].Text
	f.mu.Unlock()
	if !strings.Contains(row, " · in Telegram") {
		t.Fatalf("picker did not show the remaining provider: %q", row)
	}
}

type mattermostSwitchSource struct {
	Conversations
	rooms mattermostConnections
	wake  <-chan struct{}
}

func TestMattermostAcknowledgesCommitAfterContinueExpires(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	selected := conversation.Conversation{ID: "selected", OwnerID: w.owner, SessionID: "sandbox", Status: conversation.StatusActive, EventSeq: 42}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: selected},
		sandbox: session.Record{ID: selected.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless,
			Status: session.StateReady, RuntimeReachable: true},
		afterInsert: func() error { cancel(); return chatintegrations.ErrConnectUnconfirmed }}
	w.service.deps.Links = store
	w.service.deps.Conversations = mattermostSwitchSource{Conversations: f, rooms: store, wake: make(chan struct{})}
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	target := chatintegrations.ConnectRoom{SessionID: selected.SessionID, ConversationID: selected.ID, Name: "europa"}
	r.mu.Lock()
	err := w.applyConnect(ctx, r, w.boundUser(), chatintegrations.ChatLink{}, target)
	reader := r.output.Reader
	r.mu.Unlock()
	if ctx.Err() == nil || err != nil {
		t.Fatalf("the committed insert was not confirmed by exact readback: %v", err)
	}
	if reader == nil || reader.Generation != "created-generation" || !slices.Contains(f.messages(), "Connected to europa.") {
		t.Fatalf("the committed link did not start delivery and receive a reply: %q", f.messages())
	}
}

func (s mattermostSwitchSource) Get(ctx context.Context, _, id string) (conversation.Conversation, error) {
	return s.rooms.ConversationByID(ctx, id)
}

func (s mattermostSwitchSource) Events(ctx context.Context, owner, id string, _ uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	room, err := s.Get(ctx, owner, id)
	return nil, s.wake, room, err
}

func (mattermostSwitchSource) ReleaseWaiter(string, <-chan struct{}) {}

func TestMattermostSwitchJoinsOldReaderAndSeedsNewLink(t *testing.T) {
	for _, status := range []session.State{session.StateReady, session.StateFailed, session.StateIncompatible, session.StateDeleted} {
		t.Run(string(status), func(t *testing.T) { checkSwitchFromSandbox(t, status) })
	}
}

func checkSwitchFromSandbox(t *testing.T, status session.State) {
	t.Helper()
	f, w, r := newRoomSettingsFixture(t, true)
	previous := f.snapshot.Clone()
	previous.OwnerID, previous.SessionID, previous.Status = w.owner, "previous-sandbox", conversation.StatusActive
	selected := previous.Clone()
	selected.ID, selected.SessionID, selected.EventSeq = "selected-conversation", "selected-sandbox", 42
	sandbox := func(id, name string) session.Record {
		return session.Record{ID: id, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady,
			RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: name}}
	}
	store := mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: selected}, previous: previous,
		sandbox: sandbox(selected.SessionID, "europa"), previousSandbox: sandbox(previous.SessionID, "himalia")}
	store.previousSandbox.Status = status
	store.previousSandbox.RuntimeReachable = status == session.StateReady
	oldLink := Link{w.server, r.id, previous.ID}
	if err := store.InsertMattermostLinkAt(t.Context(), oldLink, previous.EventSeq); err != nil {
		t.Fatal(err)
	}
	w.service.deps.Links = store
	w.service.deps.Conversations = mattermostSwitchSource{Conversations: f, rooms: store, wake: make(chan struct{})}
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	r.mu.Lock()
	err := w.resumeRoom(t.Context(), r, oldLink, previous.Snapshot())
	old := r.output.Reader
	r.mu.Unlock()
	if err != nil || old == nil {
		t.Fatalf("starting the previous link: %v", err)
	}
	click := func(label string) {
		t.Helper()
		response, err := w.service.Action(roomButton(t, w, r, label))
		if err != nil || response.EphemeralText != "" {
			t.Fatalf("%s: %+v, %v", label, response, err)
		}
	}

	w.onPost(r, post{ID: "switch-room", ChannelID: r.id, UserID: w.boundUser(), Message: "connect"})
	click("europa")
	r.mu.Lock() // The action publishes its confirmation before releasing the room.
	f.mu.Lock()
	confirmation := f.card.Text
	f.mu.Unlock()
	r.mu.Unlock()
	want := "This chat will disconnect from himalia."
	switch status {
	case session.StateFailed, session.StateIncompatible:
		want = "This chat will disconnect from the previous room. Its sandbox is unavailable."
	case session.StateDeleted:
		want = "Delivery of the last message is not confirmed."
	}
	if !strings.Contains(confirmation, want) || strings.Contains(confirmation, "has ended") || strings.Contains(confirmation, "keep running") != (status == session.StateReady) {
		t.Fatalf("unexpected confirmation: %q", confirmation)
	}
	if link, err := w.link(t.Context(), r); err != nil || link != oldLink {
		t.Fatalf("detached before Continue: %+v %v", link, err)
	}
	click("Continue")
	r.mu.Lock()
	active := r.output.Reader
	r.mu.Unlock()
	if active == nil || active == old {
		t.Fatal("the selected sandbox has no replacement reader")
	}
	select {
	case <-old.Done:
	default:
		t.Fatal("the previous reader was not joined")
	}
	link, err := w.link(t.Context(), r)
	if err != nil || link.ConversationID != selected.ID {
		t.Fatalf("connected link = %+v, %v", link, err)
	}
	cp, err := store.MattermostCheckpoint(t.Context(), link)
	if err != nil || cp.Seq != selected.EventSeq || cp.Generation == old.Generation {
		t.Fatalf("connected checkpoint = %+v, %v", cp, err)
	}
}

type departingTelegram struct{ link *chatintegrations.ChatLink }

func (d departingTelegram) ReserveChatDetach(_ context.Context, _ string, expected chatintegrations.ChatLink) (chatintegrations.ChatDetach, func(), error) {
	if *d.link != expected {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectRoomChanged
	}
	return chatintegrations.ChatDetach{Unlink: func(context.Context) error {
		*d.link = chatintegrations.ChatLink{}
		return nil
	}}, func() {}, nil
}

func TestMattermostContinueRequiresWarningAfterDeletion(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	f.channelInput = post{}
	links.previous.Status, links.previous.StatusReason = conversation.StatusActive, ""
	links.previousSandbox.Status = session.StateReady
	links.previousSandbox.DisplayIdentity = &session.DisplayIdentity{Name: "europa"}
	occupied := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "group", ConversationID: links.accepted.ID, Generation: "other"}
	links.remote = occupied
	w.service.deps.Connections.Telegram = departingTelegram{link: &links.remote}
	w.service.deps.Conversations = mattermostSwitchSource{Conversations: f, rooms: links.mattermostConnections, wake: make(chan struct{})}
	click := func(label string) string {
		t.Helper()
		response, err := w.service.Action(roomButton(t, w, r, label))
		if err != nil || response.EphemeralText != "" {
			t.Fatalf("%s: %+v, %v", label, response, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return f.currentCard().Text
	}
	postRoomCommand(w, r, "show-picker", "", "connect")
	if text := click("himalia"); !strings.Contains(text, "will keep running") {
		t.Fatalf("live confirmation: %q", text)
	}

	links.previousSandbox.Status = session.StateDeleted
	text := click("Continue")
	if links.remote != occupied || links.deletes != 0 || links.link != f.link.link || !strings.Contains(text, "Choose a running sandbox") {
		t.Fatalf("stale Continue changed a link: remote=%+v local=%+v deletes=%d text=%q", links.remote, links.link, links.deletes, text)
	}
	text = click("himalia")
	if !strings.Contains(text, chatintegrations.DeletedSandboxNotice) || !strings.Contains(text, "another chat") {
		t.Fatalf("missing warning: %q", text)
	}
	click("Continue")
	if links.remote != (chatintegrations.ChatLink{}) || links.deletes != 1 || links.link.ConversationID != links.accepted.ID {
		t.Fatalf("confirmed switch failed: remote=%+v local=%+v deletes=%d", links.remote, links.link, links.deletes)
	}
}
