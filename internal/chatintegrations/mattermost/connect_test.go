package mattermost

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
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

func (s mattermostConnections) OpenConversationIDOn(_ context.Context, _, id string) (string, error) {
	if id != "" && id == s.previous.SessionID {
		return s.previous.ID, nil
	}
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
	groups := f.currentGroups()
	if len(groups) != 1 || groups[0].Title != "Running sandboxes" || len(groups[0].Actions) != 1 || groups[0].Actions[0].Name != "himalia" ||
		!strings.HasPrefix(groups[0].Text, "1. himalia · team/project") || !strings.HasSuffix(groups[0].Text, " · in Telegram") {
		t.Fatalf("wrong picker: %+v", groups)
	}
	t.Logf("Mattermost picker title %q; row %q; button %q", groups[0].Title, groups[0].Text, groups[0].Actions[0].Name)
	pressRoomButton(t, w, r, "himalia")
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
	action := roomButton(t, w, r, "himalia")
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

type newAfterCloseLinks struct {
	mattermostConnections
	advances         int
	deleteErr        error
	deleteACKLost    bool
	afterDelete      context.CancelFunc
	deletes          int
	beforeCheckpoint func()
	checkpointErr    error
	closes           []terminal.CloseOperation
}

func (s *newAfterCloseLinks) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return s.closes, nil
}

func (s *newAfterCloseLinks) MattermostCheckpoint(ctx context.Context, link Link) (OutputCheckpoint, error) {
	if s.beforeCheckpoint != nil {
		s.beforeCheckpoint()
	}
	if s.checkpointErr != nil {
		return OutputCheckpoint{}, s.checkpointErr
	}
	return s.replayLinkStore.MattermostCheckpoint(ctx, link)
}

func (s *newAfterCloseLinks) AdvanceMattermostInputPosition(ctx context.Context, link Link, generation string, before *InputPosition, next InputPosition) (bool, error) {
	s.advances++
	return s.historyLinks.AdvanceMattermostInputPosition(ctx, link, generation, before, next)
}

func (s *newAfterCloseLinks) DeleteMattermostLink(ctx context.Context, link Link, generation string) error {
	s.deletes++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	err := s.replayLinkStore.DeleteMattermostLink(ctx, link, generation)
	if err == nil && s.afterDelete != nil {
		s.afterDelete()
	}
	if err == nil && s.deleteACKLost {
		return context.DeadlineExceeded
	}
	return err
}

func linkedAfterClose(t *testing.T) (*roomSettingsFixture, *worker, *room, *newAfterCloseLinks) {
	t.Helper()
	return linkClosedRoom(newRoomSettingsFixture(t, true))
}

func linkClosedRoom(f *roomSettingsFixture, w *worker, r *room) (*roomSettingsFixture, *worker, *room, *newAfterCloseLinks) {
	f.channelInput = post{ID: "new-after-close", ChannelID: r.id, UserID: w.boundUser(), Message: " /NeW ", CreateAt: 11}
	f.snapshot.OwnerID, f.snapshot.EventSeq = w.owner, 7
	f.snapshot.Status, f.snapshot.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
	f.snapshot.Participants = f.snapshot.Participants[:1]
	links := &newAfterCloseLinks{mattermostConnections: mattermostConnections{createdRoomLinks: &createdRoomLinks{accepted: f.snapshot}}}
	links.sandbox = session.Record{ID: f.snapshot.SessionID, OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateDeleted}
	links.link = f.link.link
	links.cursor = delivery.Checkpoint{Generation: "old", Seeded: true, Seq: f.snapshot.EventSeq}
	links.input = &InputPosition{CreateAt: 10, PostID: "creation-boundary"}
	w.service.deps.Links = links
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: links, Sandboxes: links, Fence: links}
	return f, w, r, links
}

func TestMattermostNewAfterSandboxClosed(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
	err := w.catchUpChannelInput(t.Context(), r, links, target)
	if !errors.Is(err, delivery.ErrLinkChanged) || links.link != (Link{}) || links.advances != 0 {
		t.Fatalf("new after web close: err=%v link=%+v advances=%d posts=%q", err, links.link, links.advances, f.messages())
	}
	roomButton(t, w, r, "Next")
	if len(f.messages()) != 1 || len(f.sent) != 0 || len(f.creates) != 0 {
		t.Fatalf("expected just the wizard, got posts=%q sent=%v creates=%v", f.messages(), f.sent, f.creates)
	}
}

func TestMattermostNewDoesNotFollowReplacementGeneration(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	// The post passed the history checks, but the same conversation was
	// reconnected before the terminal delivery check.
	links.beforeCheckpoint = func() { links.cursor.Generation = "replacement" }
	w.readChannelInput(r, f.channelInput, links)
	if links.link != f.link.link || links.cursor.Generation != "replacement" || links.advances != 0 || r.wizard != nil || len(f.messages()) != 0 {
		t.Fatalf("new crossed generations: link=%+v advances=%d posts=%q", links.link, links.advances, f.messages())
	}
}

func TestMattermostNewKeepsUnconfirmedOrLiveLink(t *testing.T) {
	for _, scenario := range []string{
		"active", "pair", "other reason", "stop pending", "delivery pending", "unseeded",
		"checkpoint unavailable", "unconfirmed delete", "access lost", "thread",
	} {
		t.Run(scenario, func(t *testing.T) {
			f, w, r, links := linkedAfterClose(t)
			links.sandbox.Status = session.StateReady
			switch scenario {
			case "active", "pair":
				f.snapshot.Status, f.snapshot.StatusReason = conversation.StatusActive, ""
				if scenario == "pair" {
					f.snapshot.Participants = append(f.snapshot.Participants, conversation.Participant{Role: conversation.Peer})
				}
			case "other reason":
				f.snapshot.StatusReason = conversation.ReasonProcessStopped
			case "stop pending":
				f.snapshot.Status = conversation.StatusActive
				f.snapshot.StopStatus, f.snapshot.StopReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
			case "delivery pending":
				links.cursor.Seq--
			case "unseeded":
				links.cursor.Seeded = false
			case "checkpoint unavailable":
				links.checkpointErr = context.DeadlineExceeded
			case "unconfirmed delete":
				links.deleteErr = context.DeadlineExceeded
			case "access lost":
				f.ownerMember.Store(false)
			case "thread":
				f.channelInput.RootID = "root"
			}
			links.accepted = f.snapshot
			w.readChannelInput(r, f.channelInput, links)
			if links.link != f.link.link || links.cursor.Generation != "old" || r.wizard != nil || len(f.creates) != 0 || len(f.sent) != 0 {
				t.Fatalf("new changed the room: link=%+v posts=%q", links.link, f.messages())
			}
			if scenario == "other reason" {
				text := strings.Join(f.messages(), " ")
				if strings.Contains(text, "running") || !strings.Contains(text, "disconnect") {
					t.Fatalf("missing explicit disconnect: %q", text)
				}
			}
			if scenario == "active" || scenario == "pair" {
				if !strings.Contains(strings.Join(f.messages(), "\n"), "is running in this channel") {
					t.Fatalf("missing running room refusal: %q", f.messages())
				}
			}
		})
	}
}

func pickerAfterClose(t *testing.T) (*roomSettingsFixture, *worker, *room, *newAfterCloseLinks) {
	t.Helper()
	return prepareClosePicker(linkedAfterClose(t))
}

func prepareClosePicker(f *roomSettingsFixture, w *worker, r *room, links *newAfterCloseLinks) (*roomSettingsFixture, *worker, *room, *newAfterCloseLinks) {
	f.channelInput.Message = "connect"
	links.previous, links.previousSandbox = links.accepted, links.sandbox
	links.previousSandbox.DisplayIdentity = &session.DisplayIdentity{Name: "himalia"}
	// A new sandbox may reuse the name released by the old one.
	links.sandbox = session.Record{ID: "new-session", OwnerID: w.owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}
	links.accepted = conversation.Conversation{ID: "new-room", SessionID: links.sandbox.ID, OwnerID: w.owner, Status: conversation.StatusActive, EventSeq: 12}
	return f, w, r, links
}

func TestMattermostConnectAfterRestartRetiresOnlyClosedGeneration(t *testing.T) {
	for _, reason := range []string{conversation.ReasonSandboxClosed, "user_stopped"} {
		t.Run(reason, func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			links.previous.StatusReason = reason
			links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseDeleted}}
			w.cancel()
			w.tasks.Wait()
			restarted := connectMembershipTestWorker(t, w.service, w.config.ServerURL)
			channel := restarted.room(r.id)
			target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
			err := restarted.catchUpChannelInput(t.Context(), channel, links, target)
			if !errors.Is(err, delivery.ErrLinkChanged) || links.link != (Link{}) || links.advances != 0 || len(f.messages()) != 1 || channel.commandGeneration != "" {
				t.Fatalf("restart: err=%v link=%+v advances=%d posts=%q", err, links.link, links.advances, f.messages())
			}
			roomButton(t, restarted, channel, "himalia")
		})
	}
}

// Keep the posts in one timestamp group so the fixture serves all of
// them from the same creation boundary, ordered by increasing post ID.
func (s *newAfterCloseLinks) command(f *roomSettingsFixture, w *worker, r *room, command string) {
	f.channelInput.ID += "-" + command
	f.channelInput.Message = command
	w.readChannelInput(r, f.channelInput, s)
}

func TestMattermostConnectDeletedBeforeStopWaitsForFinalDelivery(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	links.previous.Status, links.previous.StatusReason = conversation.StatusActive, ""
	links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseDeleted}}
	w.cancel()
	w.tasks.Wait()
	w = connectMembershipTestWorker(t, w.service, w.config.ServerURL)
	r = w.room(r.id)
	old := links.link

	// A checkpoint at N covers all known events but the runner still owes a stop.
	links.command(f, w, r, "new")
	if links.link != old || links.deletes != 0 || r.wizard != nil || !strings.Contains(strings.Join(f.messages(), " "), "last message") {
		t.Fatalf("new before stop: link=%+v posts=%q", links.link, f.messages())
	}
	links.command(f, w, r, "connect")
	if links.link != old || links.deletes != 0 {
		t.Fatal("connect retired an active conversation")
	}
	pressRoomButton(t, w, r, "himalia")
	text := f.currentCard().Text
	if !strings.Contains(text, "sandbox has been deleted") || !strings.Contains(text, "last message") || strings.Contains(text, "has ended") || strings.Contains(text, "keep running") {
		t.Fatalf("unexpected confirmation: %q", text)
	}
	// The runner saves the terminal event while the confirmation is visible.
	links.previous.Status, links.previous.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
	links.previous.EventSeq++
	links.previous.Unpublished = 1
	pressRoomButton(t, w, r, "Continue")
	links.command(f, w, r, "connect")
	if links.link != old || links.deletes != 0 || !strings.Contains(strings.Join(f.messages(), " "), "final updates") {
		t.Fatalf("N+1 not delivered: link=%+v posts=%q", links.link, f.messages())
	}
	links.previous.Unpublished = 0
	links.cursor.Seq++
	advances := links.advances
	links.command(f, w, r, "connect")
	if links.link != (Link{}) || links.deletes != 1 || links.advances != advances || r.commandGeneration != "" {
		t.Fatalf("after N+1: link=%+v deletes=%d advances=%d", links.link, links.deletes, links.advances)
	}
	roomButton(t, w, r, "himalia")
}

func TestMattermostUnavailableSandboxAllowsExplicitDisconnect(t *testing.T) {
	for _, status := range []session.State{session.StateFailed, session.StateIncompatible} {
		t.Run(string(status), func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			links.previous.Status, links.previous.StatusReason = conversation.StatusActive, ""
			links.previousSandbox.Status = status
			if status == session.StateFailed {
				links.previousSandbox.Lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryRequired}
			}
			links.command(f, w, r, "new")
			if links.link != f.link.link || links.deletes != 0 || r.wizard != nil || !strings.Contains(strings.Join(f.messages(), " "), "sandbox is unavailable") {
				t.Fatalf("new: link=%+v posts=%q", links.link, f.messages())
			}
			links.command(f, w, r, "disconnect")
			if links.link != (Link{}) || links.deletes != 1 || links.previousSandbox.Status != status || !slices.Contains(f.messages(), chatintegrations.ChatDisconnected) {
				t.Fatalf("disconnect: link=%+v deletes=%d posts=%q", links.link, links.deletes, f.messages())
			}
		})
	}
}

func TestMattermostConnectWaitsForFinalCheckpoint(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	links.previous.Unpublished = 1
	links.cursor.Seq--
	w.readChannelInput(r, f.channelInput, links)
	if links.link != f.link.link || r.interaction != nil || !strings.Contains(strings.Join(f.messages(), " "), "final updates") {
		t.Fatalf("pending outbox was skipped: %+v, %v", links.link, f.messages())
	}
	links.previous.Unpublished = 0
	links.cursor.Seq++
	f.channelInput.ID = "next-connect"
	f.channelInput.CreateAt++
	before := links.advances
	w.readChannelInput(r, f.channelInput, links)
	if links.link != (Link{}) || links.advances != before {
		t.Fatalf("old cursor advanced: %+v %d", links.link, links.advances)
	}
	roomButton(t, w, r, "himalia")
}

func TestMattermostConnectPreservesCloseAndNewerGeneration(t *testing.T) {
	for _, scenario := range []string{"question", "closing", "generation before lock", "generation at checkpoint", "unavailable", "access lost", "stop intent"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
			switch scenario {
			case "question", "closing":
				links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseState(scenario)}}
			case "generation before lock":
				links.cursor.Generation = "replacement"
			case "generation at checkpoint":
				links.beforeCheckpoint = func() { links.cursor.Generation = "replacement" }
			case "unavailable":
				links.checkpointErr = context.DeadlineExceeded
			case "access lost":
				f.ownerMember.Store(false)
			case "stop intent":
				links.previous.Status, links.previous.StopStatus = conversation.StatusActive, conversation.StatusStopped
			}
			r.mu.Lock()
			_, _, err := w.routePost(t.Context(), r, f.channelInput, &target)
			r.mu.Unlock()
			if strings.HasPrefix(scenario, "generation") && !errors.Is(err, delivery.ErrLinkChanged) {
				t.Fatalf("stale input: %v", err)
			}
			if links.link != f.link.link || r.interaction != nil || strings.Contains(strings.Join(f.messages(), " "), "running") {
				t.Fatalf("unsafe connection: %+v %q", links.link, f.messages())
			}
		})
	}
}

func TestMattermostConnectRequiresExplicitSwitchFromEndedRoom(t *testing.T) {
	for _, reason := range []string{"user_stopped", conversation.ReasonSandboxDeleteIncomplete, "failed"} {
		t.Run(reason, func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			links.previous.StatusReason = reason
			if reason == "failed" {
				links.previous.Status = conversation.StatusFailed
			}
			links.previousSandbox.Status = session.StateReady
			links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseKept}}
			w.readChannelInput(r, f.channelInput, links)
			pressRoomButton(t, w, r, "himalia")
			if links.link != f.link.link || !strings.Contains(f.card.Text, "has ended") || strings.Contains(f.card.Text, "keep running") {
				t.Fatalf("wrong confirmation: %q", f.card.Text)
			}
			roomButton(t, w, r, "Continue")
		})
	}
}

func TestMattermostConnectDoesNotResetCloseWatcher(t *testing.T) {
	synctest.Test(t, checkMattermostConnectDoesNotResetCloseWatcher)
}

func checkMattermostConnectDoesNotResetCloseWatcher(t *testing.T) {
	f, w, r, links := prepareClosePicker(linkClosedRoom(roomSettingsWithServer(t, pipeServer, true)))
	final := terminal.CloseOperation{ID: "close", OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseDeleted}
	links.closes = []terminal.CloseOperation{final}
	w.service.deps.CloseOps = &roomCloseFixture{loaded: final}
	pending := final
	pending.State = terminal.CloseDeleting
	r.mu.Lock()
	r.beginCommand("", links.cursor.Generation)
	w.presentClose(t.Context(), r, links.link, pending, false)
	watcher := r.interaction
	_, _, err := w.routePost(t.Context(), r, f.channelInput, nil)
	preserved := watcher != nil && watcher == r.interaction && r.closeOperation == final.ID && links.link == f.link.link
	r.mu.Unlock()
	if err != nil || !preserved {
		t.Fatalf("connect replaced the close result: %v", err)
	}
	w.tasks.Wait()
	if links.link != (Link{}) || links.deletes != 1 || !strings.Contains(f.card.Text, "Sandbox closed.") {
		t.Fatalf("missing final close edit: %q, deletes=%d", f.card.Text, links.deletes)
	}
}

func TestMattermostDisconnectSettlesRefusalAndLostAcknowledgement(t *testing.T) {
	for _, scenario := range []string{"refused", "lost acknowledgement"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, r, links := linkedAfterClose(t)
			f.channelInput.Message = "disconnect"
			if scenario == "refused" {
				links.deleteErr = errors.New("write refused")
			} else {
				links.deleteACKLost = true
			}
			target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
			err := w.catchUpChannelInput(t.Context(), r, links, target)
			if links.input.PostID != f.channelInput.ID || links.deletes != 1 {
				t.Fatalf("disconnect was not settled once: %+v, deletes=%d", links.input, links.deletes)
			}
			if scenario == "lost acknowledgement" {
				if !errors.Is(err, delivery.ErrLinkChanged) || links.link != (Link{}) || !slices.Equal(f.messages(), []string{chatintegrations.ChatDisconnected}) {
					t.Fatalf("lost ACK: %v %v", err, f.messages())
				}
				return
			}
			if err != nil || links.link != target.link || !strings.Contains(strings.Join(f.messages(), " "), "still connected") {
				t.Fatalf("refusal: %v %v", err, f.messages())
			}
			links.deleteErr = nil
			if err := w.catchUpChannelInput(t.Context(), r, links, target); err != nil || links.deletes != 1 {
				t.Fatalf("replayed disconnect: %v, deletes=%d", err, links.deletes)
			}
			f.channelInput.ID = "retry-disconnect"
			f.channelInput.CreateAt++
			if err := w.catchUpChannelInput(t.Context(), r, links, target); !errors.Is(err, delivery.ErrLinkChanged) || links.deletes != 2 || links.link != (Link{}) {
				t.Fatalf("new command did not retry: %v, deletes=%d", err, links.deletes)
			}
		})
	}
}

func (s mattermostConnections) OpenChatConversations(context.Context, string, []string) ([]conversation.Conversation, error) {
	return []conversation.Conversation{s.previous, s.accepted}, nil
}
func (s mattermostConnections) ChatProfileNames(context.Context, string, []string) (map[string]string, error) {
	return nil, nil
}

// Install the next generation after the first empty read, before routing
// the socket post. The new input boundary already includes that post.
type linkAfterEmptyRead struct {
	*newAfterCloseLinks
	install func()
}

func (s *linkAfterEmptyRead) MattermostLink(ctx context.Context, instance, channel string) (Link, error) {
	link, err := s.newAfterCloseLinks.MattermostLink(ctx, instance, channel)
	if errors.Is(err, ErrNoLink) && s.install != nil {
		s.install()
		s.install = nil
	}
	return link, err
}

func TestMattermostEmptyReadCannotTargetNewConnection(t *testing.T) {
	for _, command := range []string{"disconnect", "connect", "new"} {
		t.Run(command, func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			links.link = Link{}
			links.cursor = delivery.Checkpoint{}
			links.input = nil
			f.channelInput.Message = command
			connected := Link{Instance: w.server, ChannelID: r.id, ConversationID: links.accepted.ID}
			boundary := InputPosition{CreateAt: f.channelInput.CreateAt, PostID: f.channelInput.ID, After: f.channelInput.ID}
			view := &interaction{}
			store := &linkAfterEmptyRead{newAfterCloseLinks: links, install: func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				generation, err := links.InsertMattermostConnectedLink(t.Context(), connected, links.accepted.EventSeq, boundary)
				if err != nil {
					t.Fatal(err)
				}
				r.beginCommand("", generation)
				r.interaction = view
			}}
			w.service.deps.Links = store
			w.readChannelInput(r, f.channelInput, store)
			if links.deletes != 0 || links.link != connected || links.input == nil || *links.input != boundary || links.advances != 0 ||
				r.interaction != view || r.commandGeneration != "created-generation" || len(f.messages()) != 0 {
				t.Fatalf("old %s reached a new link: link=%+v input=%+v deletes=%d posts=%q", command, links.link, links.input, links.deletes, f.messages())
			}
		})
	}
}

func TestMattermostCloseUnlinkRefusalReleasesWatcher(t *testing.T) {
	for _, command := range []string{"connect", "new"} {
		t.Run(command, func(t *testing.T) {
			f, w, r, links := pickerAfterClose(t)
			final := terminal.CloseOperation{ID: "close", OwnerID: w.owner, SessionID: links.previous.SessionID, State: terminal.CloseDeleted}
			links.closes = []terminal.CloseOperation{final}
			links.deleteErr = errors.New("write refused")
			r.mu.Lock()
			r.beginCommand("", links.cursor.Generation)
			r.interaction = &interaction{}
			w.presentClose(t.Context(), r, links.link, final, false)
			r.mu.Unlock()
			if r.interaction != nil || r.closeOperation != final.ID || links.deletes != 1 || links.link != f.link.link {
				t.Fatalf("after refusal: watcher=%v operation=%q deletes=%d", r.interaction != nil, r.closeOperation, links.deletes)
			}
			links.deleteErr = nil
			f.channelInput.Message = command
			w.readChannelInput(r, f.channelInput, links)
			if links.link != (Link{}) || links.deletes != 2 || strings.Contains(strings.Join(f.messages(), " "), "still closing") {
				t.Fatalf("command stayed blocked: %q", f.messages())
			}
			if command == "connect" {
				roomButton(t, w, r, "himalia")
			} else if r.wizard == nil {
				t.Fatal("new did not open the wizard")
			}
		})
	}
}

func TestMattermostConnectAfterLostCleanupAcknowledgement(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	links.deleteACKLost, links.afterDelete = true, cancel
	target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
	err := w.catchUpChannelInput(ctx, r, links, target)
	if ctx.Err() == nil || !errors.Is(err, delivery.ErrLinkChanged) || links.link != (Link{}) || links.deletes != 1 || links.advances != 0 ||
		len(f.messages()) != 1 || !strings.Contains(f.messages()[0], "Choose a running sandbox") || r.commandGeneration != "" {
		t.Fatalf("lost ACK: err=%v link=%+v deletes=%d advances=%d posts=%q", err, links.link, links.deletes, links.advances, f.messages())
	}
	roomButton(t, w, r, "himalia")
}

func TestMattermostDisconnectResumesReaderAfterFailedCheck(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	f.channelInput = post{}
	links.previous.Status, links.previous.StatusReason = conversation.StatusActive, ""
	links.previousSandbox.Status = session.StateReady
	w.service.deps.Conversations = mattermostSwitchSource{Conversations: f, rooms: links.mattermostConnections, wake: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	current := w.chatAddress(r)
	current.ConversationID, current.Generation = links.link.ConversationID, links.cursor.Generation
	done := make(chan struct{})
	old := &roomReader{Context: ctx, Generation: current.Generation, Done: done, Cancel: func() { cancel(); close(done) }}
	r.mu.Lock()
	r.output.Reader = old
	err := w.detachChat(ctx, r, w.boundUser(), current, false)
	resumed := make(chan struct{})
	links.beforeCheckpoint = sync.OnceFunc(func() { close(resumed) })
	r.mu.Unlock()
	if err == nil || ctx.Err() == nil || links.deletes != 0 || links.link != f.link.link {
		t.Fatalf("post-stop check: err=%v deletes=%d link=%+v", err, links.deletes, links.link)
	}
	select {
	case <-resumed:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery did not resume")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if reader := r.output.Reader; reader == nil || reader == old || reader.Generation != current.Generation {
		t.Fatal("reader was not restored for the live generation")
	}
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

func TestMattermostWebDeletionDetachesChatWithoutCommand(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	f.channelInput = post{}
	var changed []string
	w.service.deps.ConversationChanged = func(_, sessionID string) { changed = append(changed, sessionID) }
	// The conversation stops before the web close finishes deleting.
	links.sandbox.Status = session.StateDeleting
	links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: f.snapshot.SessionID, State: terminal.CloseDeleting}}
	discoverDrained(t, w, r)
	if links.link != f.link.link || links.deletes != 0 {
		t.Fatalf("a pending close lost its link: %+v", links.link)
	}
	links.sandbox.Status = session.StateDeleted
	links.closes[0].State = terminal.CloseDeleted
	w.discover()
	if links.link != (Link{}) || links.deletes != 1 || r.output.Reader != nil || !slices.Equal(changed, []string{f.snapshot.SessionID}) {
		t.Fatalf("web deletion kept the chat connected: link=%+v deletes=%d changed=%v", links.link, links.deletes, changed)
	}
	if len(f.messages()) != 0 || f.cardEdits != 0 {
		t.Fatalf("automatic detach wrote to the channel: %q", f.messages())
	}
}

func TestMattermostRestartDetachesDeliveredClosedRoom(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	f.channelInput = post{}
	w.cancel()
	w.tasks.Wait()
	restarted := connectMembershipTestWorker(t, w.service, w.config.ServerURL)
	discoverDrained(t, restarted, restarted.room(r.id))
	if links.link != (Link{}) || links.deletes != 1 || len(f.messages()) != 0 {
		t.Fatalf("restart kept the closed room: link=%+v deletes=%d posts=%q", links.link, links.deletes, f.messages())
	}
}

// closedRoomEvents serves the last events of a closed room.
type closedRoomEvents struct {
	Conversations
	room   conversation.Conversation
	events []conversation.Event
}

func (s closedRoomEvents) Events(_ context.Context, _, _ string, after uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	var next []conversation.Event
	for _, event := range s.events {
		if event.Seq > after {
			next = append(next, event)
		}
	}
	return next, nil, s.room, nil
}

func TestMattermostWebOnlyFileDoesNotHoldAClosedRoom(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	f.channelInput = post{}
	last := f.snapshot.EventSeq
	w.service.deps.Conversations = closedRoomEvents{Conversations: f, room: f.snapshot, events: []conversation.Event{{
		Seq: last, Type: conversation.EventAgentFileExport, Role: conversation.Primary,
		Data: map[string]any{"name": "report.txt", "size": int64(4)}, FileExport: &conversation.FileExportRef{SessionID: f.snapshot.SessionID}}}}
	links.cursor.Seq = last - 1
	discoverDrained(t, w, r)
	if links.link != (Link{}) || links.deletes != 1 || len(f.messages()) != 0 {
		t.Fatalf("a web-only file kept the closed room: link=%+v deletes=%d posts=%q", links.link, links.deletes, f.messages())
	}
}

func TestMattermostDiscoveryKeepsUnfinishedRoom(t *testing.T) {
	for _, scenario := range []string{"live", "final event undelivered", "close question", "sandbox kept", "access lost"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, r, links := linkedAfterClose(t)
			f.channelInput = post{}
			switch scenario {
			case "live":
				links.sandbox.Status = session.StateReady
				links.accepted.Status, links.accepted.StatusReason = conversation.StatusActive, ""
			case "final event undelivered":
				links.cursor.Seq--
			case "close question":
				links.closes = []terminal.CloseOperation{{OwnerID: w.owner, SessionID: f.snapshot.SessionID, State: terminal.CloseQuestion}}
			case "sandbox kept":
				links.sandbox.Status = session.StateReady
				links.accepted.StatusReason = "user_stopped"
			case "access lost":
				f.ownerMember.Store(false)
			}
			discoverDrained(t, w, r)
			if links.link != f.link.link || links.deletes != 0 {
				t.Fatalf("discovery detached the room: link=%+v deletes=%d", links.link, links.deletes)
			}
		})
	}
}

// closingFence starts a close between the first check and the sandbox gate.
type closingFence struct{ *newAfterCloseLinks }

func (s closingFence) HoldSessionForChatUnlink(context.Context, string, string) (func(), error) {
	s.closes = []terminal.CloseOperation{{OwnerID: s.accepted.OwnerID, SessionID: s.accepted.SessionID, State: terminal.CloseDeleting}}
	return func() {}, nil
}

func TestMattermostNewExplainsCloseStartedDuringDetach(t *testing.T) {
	f, w, r, links := linkedAfterClose(t)
	w.service.deps.Connections.Fence = closingFence{links}
	w.readChannelInput(r, f.channelInput, links)
	want := []string{chatintegrations.ConnectFailure(chatintegrations.ErrLinkFinishing)}
	if links.link != f.link.link || r.wizard != nil || !slices.Equal(f.messages(), want) {
		t.Fatalf("refusal: link=%+v posts=%q", links.link, f.messages())
	}
}

func TestMattermostNamedConnectResolvesBeforeRetiringLink(t *testing.T) {
	f, w, r, links := pickerAfterClose(t)
	target := commandTarget{post: f.channelInput, link: links.link, generation: links.cursor.Generation}
	f.channelInput.Message = "connect redis"
	if err := w.catchUpChannelInput(t.Context(), r, links, target); err != nil || links.deletes != 0 || len(f.sent) != 1 || f.sent[0].Text != "connect redis" {
		t.Fatalf("miss retired the link or lost input: %v, sent=%+v", err, f.sent)
	}
	f.channelInput.ID += "-match"
	f.channelInput.Message = "connect himalia"
	links.remote = chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "other", ConversationID: links.accepted.ID, Generation: "remote"}
	if err := w.catchUpChannelInput(t.Context(), r, links, target); !errors.Is(err, delivery.ErrLinkChanged) || links.deletes != 1 || links.advances != 1 {
		t.Fatalf("matched after close: %v, deletes=%d advances=%d", err, links.deletes, links.advances)
	}
	roomButton(t, w, r, "Continue")
}
