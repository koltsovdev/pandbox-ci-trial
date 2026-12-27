package telegram

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type telegramSwitchSource struct {
	Conversations
	rooms telegramConnections
}

func TestTelegramAcknowledgesCommitAfterContinueExpires(t *testing.T) {
	f := setupChatFixture(t)
	w, r := f.worker, f.worker.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	f.links.link = Link{}
	selected := f.source.current.Clone()
	selected.OwnerID, selected.SessionID, selected.Status, selected.EventSeq = w.owner, "sandbox", conversation.StatusActive, 42
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := telegramConnections{testLinks: f.links, current: selected,
		sandbox: session.Record{ID: selected.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless,
			Status: session.StateReady, RuntimeReachable: true},
		afterInsert: func() error { cancel(); return chatintegrations.ErrConnectUnconfirmed }}
	w.service.deps.Links = store
	w.service.deps.Conversations = telegramSwitchSource{Conversations: f.source, rooms: store}
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	target := chatintegrations.ConnectRoom{SessionID: selected.SessionID, ConversationID: selected.ID, Name: "europa"}
	r.mu.Lock()
	err := w.applyConnect(ctx, r, testOwner, chatintegrations.ChatLink{}, target)
	reader := r.output.Reader
	r.mu.Unlock()
	if ctx.Err() == nil || err != nil {
		t.Fatalf("the committed insert was not confirmed by exact readback: %v", err)
	}
	if reader == nil || reader.Generation != *f.links.generation.Load() || f.count("Connected to europa.", r.id) != 1 {
		t.Fatal("the committed link did not start delivery and receive a reply")
	}
	assertGroupMenu(t, f, r.id, telegramRoomCommands(selected.Paired()))
}

type departingMattermost struct {
	link *chatintegrations.ChatLink
	busy bool
}

func (d departingMattermost) ReserveChatDetach(_ context.Context, owner string, expected chatintegrations.ChatLink) (chatintegrations.ChatDetach, func(), error) {
	if d.busy {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectBusy
	}
	check := func(context.Context) error {
		if owner != "owner" || *d.link != expected {
			return chatintegrations.ErrConnectRoomChanged
		}
		return nil
	}
	return chatintegrations.ChatDetach{Check: check, Unlink: func(context.Context) error {
		*d.link = chatintegrations.ChatLink{}
		return nil
	}}, func() {}, nil
}

func (s telegramSwitchSource) Get(ctx context.Context, _, id string) (conversation.Conversation, error) {
	return s.rooms.ConversationByID(ctx, id)
}

func (s telegramSwitchSource) Events(ctx context.Context, owner, id string, _ uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	room, err := s.Get(ctx, owner, id)
	return nil, nil, room, err
}

func TestTelegramSwitchLinkedChatReplacesReaderAndMenu(t *testing.T) {
	checkTelegramSwitch(t, false)
}

func TestTelegramContinueRequiresWarningAfterDeletion(t *testing.T) {
	checkTelegramSwitch(t, true)
}

func checkTelegramSwitch(t *testing.T, deleteBeforeContinue bool) {
	t.Helper()
	f := setupChatFixture(t)
	w, r := f.worker, f.worker.room(testGroup)
	r.pacer = delivery.NewPacer(0, nil)
	previous := f.source.current.Clone()
	previous.OwnerID, previous.SessionID, previous.Status = w.owner, "prior-sandbox", conversation.StatusActive
	previous.EventSeq = 5
	f.links.seq.Store(previous.EventSeq)
	selected := previous.Clone()
	selected.ID, selected.SessionID, selected.EventSeq = "new-conversation", "next-sandbox", 42
	selected.Participants = append(selected.Participants, conversation.Participant{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5"}})
	remote := chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: "server", ChatID: "another-channel", ConversationID: selected.ID, Generation: "different"}
	sandbox := func(id, name string) session.Record {
		return session.Record{ID: id, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
			DisplayIdentity: &session.DisplayIdentity{Name: name}, RepositoryPath: "team/project"}
	}
	store := telegramConnections{testLinks: f.links, current: selected, previous: previous, remote: &remote,
		sandbox: sandbox(selected.SessionID, "europa"), previousSandbox: sandbox(previous.SessionID, "himalia")}
	w.service.deps.Links = store
	w.service.deps.Conversations = telegramSwitchSource{Conversations: f.source, rooms: store}
	other := &departingMattermost{link: &remote, busy: true}
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: &store, Fence: store, Mattermost: other}
	w.installUnlinkedGroupCommands(t.Context(), testOwner)
	w.installLinkCommands(t.Context(), f.links.link, false)
	if err := w.followOutput(t.Context(), r, f.links.link); err != nil {
		t.Fatal(err)
	}
	old := r.output.Reader
	cmd := message{ID: 1, Date: 21, Chat: chat{ID: r.id, Type: chatGroup}, From: &user{ID: testOwner}, Text: "/connect"}
	if err := w.handleMessage(cmd, &roomInput{}); err != nil {
		t.Fatal(err)
	}
	f.postsMu.Lock()
	picker := f.posted[len(f.posted)-1]
	f.postsMu.Unlock()
	if !strings.Contains(picker.Text, "Connected here") || !strings.Contains(picker.Text, "europa · team/project · Pair") || !strings.Contains(picker.Text, "Connected to Mattermost") {
		t.Fatalf("wrong picker text: %q", picker.Text)
	}
	w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Connect to europa"))
	f.postsMu.Lock()
	confirm := f.edits[len(f.edits)-1]
	f.postsMu.Unlock()
	want := "Connect to europa?\n\nThis chat will disconnect from himalia. The session will keep running.\n\nThis session is connected to another chat in Mattermost. Connecting here disconnects that chat."
	if confirm.Text != want || !slices.Equal(connectButtonLabels(confirm.Keyboard), []string{"Continue", "Cancel"}) {
		t.Fatalf("switch confirmation = %+v", confirm)
	}
	w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Continue"))
	f.postsMu.Lock()
	refusal := f.edits[len(f.edits)-1].Text
	f.postsMu.Unlock()
	if !strings.HasPrefix(refusal, chatintegrations.ConnectFailure(chatintegrations.ErrConnectBusy)) || f.links.link.ConversationID != previous.ID {
		t.Fatalf("busy source changed either chat or failed to refresh the picker: %q", refusal)
	}
	assertGroupMenu(t, f, r.id, telegramRoomCommands(false))
	other.busy = false
	w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Connect to europa"))
	if deleteBeforeContinue {
		if !strings.Contains(r.form.card.text, "will keep running") {
			t.Fatalf("live confirmation: %q", r.form.card.text)
		}
		local, occupied := f.links.link, remote
		store.previousSandbox.Status, store.previousSandbox.RuntimeReachable = session.StateDeleted, false
		w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Continue"))
		if remote != occupied || f.links.link != local || r.output.Reader != old || !strings.Contains(r.form.card.text, "Choose a running sandbox") {
			t.Fatalf("stale Continue changed a link: remote=%+v local=%+v text=%q", remote, f.links.link, r.form.card.text)
		}
		w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Connect to europa"))
		if !strings.Contains(r.form.card.text, chatintegrations.DeletedSandboxNotice) || !strings.Contains(r.form.card.text, "another chat") {
			t.Fatalf("missing warning: %q", r.form.card.text)
		}
	}
	w.handleCallback(telegramConnectTap(t, r, cmd.Chat, "Continue"))
	if remote != (chatintegrations.ChatLink{}) || f.links.link.ConversationID != selected.ID || f.links.seq.Load() != selected.EventSeq || r.output.Reader == old {
		t.Fatalf("switch did not establish the new generation: link=%+v seq=%d", f.links.link, f.links.seq.Load())
	}
	select {
	case <-old.Done:
	default:
		t.Fatal("new reader started before the old reader joined")
	}
	assertGroupMenu(t, f, r.id, telegramRoomCommands(true))
	t.Logf("Telegram picker text %q; buttons %q", picker.Text, connectButtonLabels(picker.Keyboard))
	t.Logf("Telegram switch text %q; buttons %q", confirm.Text, connectButtonLabels(confirm.Keyboard))
	t.Logf("Telegram refusal %q", refusal)
}

func connectButtonLabels(keyboard *inlineKeyboard) []string {
	var labels []string
	for _, row := range keyboard.Buttons {
		for _, button := range row {
			labels = append(labels, button.Text)
		}
	}
	return labels
}

func telegramConnectTap(t *testing.T, r *room, chat chat, label string) callbackQuery {
	t.Helper()
	if r.form.menu != nil {
		for key, item := range r.form.menu.choices {
			if item.label == label {
				return callbackQuery{ID: label, From: user{ID: testOwner}, Data: key,
					Message: &message{ID: r.form.menu.messageID, Date: 21, Chat: chat}}
			}
		}
	}
	t.Fatalf("missing %q in the connect keyboard", label)
	return callbackQuery{}
}

func TestTelegramConnectProtectsFinalDeliveryAndCloseQuestion(t *testing.T) {
	for _, scenario := range []string{"ended", "delivery pending", "question before Continue"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupChatFixture(t)
			w, r := f.worker, f.worker.room(testGroup)
			r.pacer = delivery.NewPacer(0, nil)
			old := f.links.link
			prior := f.source.current.Clone()
			prior.OwnerID, prior.SessionID, prior.EventSeq = w.owner, "old-session", 5
			prior.Status, prior.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
			f.links.seq.Store(5)
			if scenario == "delivery pending" {
				f.links.seq.Store(4)
			}
			selected := conversation.Conversation{ID: "selected", SessionID: "new-session", OwnerID: w.owner, Status: conversation.StatusActive}
			store := telegramConnections{testLinks: f.links, current: selected, previous: prior,
				previousSandbox: session.Record{ID: prior.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady},
				sandbox:         session.Record{ID: selected.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: "europa"}}}
			w.service.deps.Links = store
			w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
			group := chat{ID: r.id, Type: chatGroup}
			w.openConnect(t.Context(), r, testOwner)
			w.handleCallback(telegramConnectTap(t, r, group, "Connect to europa"))
			if f.links.link != old || strings.Contains(r.form.card.text, "keep running") {
				t.Fatalf("lost current link or incorrect confirmation: %q", r.form.card.text)
			}
			if scenario == "delivery pending" {
				if !strings.Contains(r.form.card.text, "final updates") || f.links.seq.Load() != 4 {
					t.Fatalf("skipped pending delivery: %q", r.form.card.text)
				}
				return
			}
			if !strings.Contains(r.form.card.text, "has ended") {
				t.Fatalf("missing explicit confirmation: %q", r.form.card.text)
			}
			tap := telegramConnectTap(t, r, group, "Continue")
			if scenario == "question before Continue" {
				target := linkedRoom{old, *f.links.generation.Load()}
				r.closing = closeView{controlView: controlView{target: target}, operation: "close"}
				w.presentClose(t.Context(), r, target, terminal.CloseOperation{ID: "close", State: terminal.CloseQuestion, Answers: []terminal.CloseAnswer{terminal.AnswerKeep, terminal.AnswerDelete}})
				menu := r.closing.menu
				w.handleCallback(tap)
				if f.links.link != old || menu == nil || r.closing.menu != menu || len(menu.choices) != 2 || !strings.Contains(r.form.card.text, "final updates") {
					t.Fatalf("Continue lost the close question: %q", r.form.card.text)
				}
			}
		})
	}
}
