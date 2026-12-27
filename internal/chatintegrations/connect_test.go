package chatintegrations

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type connectFixture struct {
	rooms     map[string]conversation.Conversation
	sandboxes []session.Record
	links     map[string]ChatLink
	closes    []terminal.CloseOperation
	acquired  []string
}

func (f *connectFixture) add(id, roomID, name string) {
	f.sandboxes = append(f.sandboxes, session.Record{ID: id, OwnerID: "owner", LaunchMode: session.LaunchHeadless,
		Status: session.StateReady, RuntimeReachable: true, DisplayIdentity: &session.DisplayIdentity{Name: name}, RepositoryPath: "team/repo"})
	f.rooms[roomID] = conversation.Conversation{ID: roomID, OwnerID: "owner", SessionID: id, Status: conversation.StatusActive,
		EventSeq: 10, Unpublished: 2, Outbox: []conversation.Event{{Seq: 9}, {Seq: 10}},
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}}}}
}

func (f *connectFixture) List(context.Context, string) ([]session.Record, error) {
	return f.sandboxes, nil
}
func (f *connectFixture) Get(_ context.Context, owner, id string) (session.Record, error) {
	for _, sandbox := range f.sandboxes {
		if sandbox.OwnerID == owner && sandbox.ID == id {
			return sandbox, nil
		}
	}
	return session.Record{}, session.ErrNotFound
}

func (f *connectFixture) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return f.closes, nil
}

func (f *connectFixture) OpenConversationIDOn(_ context.Context, owner, sandbox string) (string, error) {
	for id, room := range f.rooms {
		if room.OwnerID == owner && room.SessionID == sandbox && !room.Status.Terminal() {
			return id, nil
		}
	}
	return "", nil
}

func (f *connectFixture) ConversationByID(_ context.Context, id string) (conversation.Conversation, error) {
	if room, ok := f.rooms[id]; ok {
		return room, nil
	}
	return conversation.Conversation{}, conversation.ErrNotFound
}

func (f *connectFixture) ChatLinksForConversations(_ context.Context, ids []string) ([]ChatLink, error) {
	var links []ChatLink
	for _, id := range ids {
		if link := f.links[id]; link != (ChatLink{}) {
			links = append(links, link)
		}
	}
	return links, nil
}

func (f *connectFixture) HoldSessionForConversation(_ context.Context, _, id string) (func(), bool, error) {
	for _, close := range f.closes {
		if close.SessionID == id {
			return nil, true, nil
		}
	}
	f.acquired = append(f.acquired, id)
	return func() {}, false, nil
}

func (f *connectFixture) HoldSessionForChatUnlink(_ context.Context, _, id string) (func(), error) {
	f.acquired = append(f.acquired, id)
	return func() {}, nil
}

func newConnectFixture() (*connectFixture, *RoomConnections) {
	f := &connectFixture{rooms: map[string]conversation.Conversation{}, links: map[string]ChatLink{}}
	f.add("sandbox-a", "room-a", "himalia")
	f.add("sandbox-b", "room-b", "europa")
	return f, &RoomConnections{Store: f, Sandboxes: f, Fence: f}
}

func TestConnectPickerFiltersAndMarksExistingProvider(t *testing.T) {
	f, c := newConnectFixture()
	f.links["room-a"] = ChatLink{Provider: IntegrationMattermost, ConversationID: "room-a", ChatID: "mm", Generation: "one"}
	f.closes = []terminal.CloseOperation{{SessionID: "sandbox-b", State: terminal.CloseQuestion}}
	for _, kind := range []string{"foreign", "interactive", "retained", "unreachable", "closed", "stopping", "service", "pair"} {
		f.add(kind, kind, kind)
		sandbox := &f.sandboxes[len(f.sandboxes)-1]
		room := f.rooms[kind]
		switch kind {
		case "foreign":
			sandbox.OwnerID, room.OwnerID = "another-owner", "another-owner"
		case "interactive":
			sandbox.LaunchMode = session.LaunchInteractive
		case "retained":
			sandbox.Status = session.StateIncompatible
		case "unreachable":
			sandbox.RuntimeReachable = false
		case "closed":
			room.Status = conversation.StatusStopped
		case "stopping":
			room.StopStatus = conversation.StatusStopped
		case "service":
			room.ServiceControlled = true
		case "pair":
			room.Participants = append(room.Participants, conversation.Participant{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}})
		}
		f.rooms[kind] = room
	}
	rows, err := c.Picker(t.Context(), "owner")
	if err != nil || len(rows) != 2 || rows[0].Name != "himalia" || rows[1].Name != "pair" {
		t.Fatalf("picker = %+v, %v", rows, err)
	}
	if !strings.Contains(rows[0].Description, "himalia · team/repo · Solo\n") ||
		!strings.Contains(rows[0].Description, "Connected to Mattermost") ||
		!strings.Contains(rows[1].Description, "team/repo · Pair\nPrimary") {
		t.Fatalf("picker descriptions = %+v", rows)
	}
}

func TestCompactConnectPickerKeepsTwoRoomsPerPage(t *testing.T) {
	f, c := newConnectFixture()
	f.add("sandbox-c", "room-c", "third")
	rows, err := c.Picker(t.Context(), "owner")
	if err != nil || len(rows) != 3 {
		t.Fatalf("compact picker: %d rooms, %v", len(rows), err)
	}
	p := ConnectPresentation{Connections: c}
	first, last := p.pickerScreen(ChatLink{}, rows, 0), p.pickerScreen(ChatLink{}, rows, 1)
	if len(first.Rows) != 2 || len(first.Actions) != 1 || first.Actions[0].Label != "Next page" ||
		len(last.Rows) != 1 || last.Rows[0].Text != rows[2].Description || len(last.Actions) != 1 || last.Actions[0].Label != "Previous page" {
		t.Fatal("unexpected compact picker pagination")
	}
}

type connectDetacher func(context.Context, string, ChatLink) (ChatDetach, func(), error)

func (d connectDetacher) ReserveChatDetach(ctx context.Context, owner string, target ChatLink) (ChatDetach, func(), error) {
	return d(ctx, owner, target)
}

func TestChatSwitchUsesBothGenerationsAndThePersistedOutbox(t *testing.T) {
	for _, provider := range []ConversationIntegration{IntegrationMattermost, IntegrationTelegram} {
		t.Run(string(provider), func(t *testing.T) {
			f, c := newConnectFixture()
			from := ChatLink{Provider: provider, Instance: "old-instance", ChatID: "old-chat", ConversationID: "room-b", Generation: "old"}
			other := IntegrationTelegram
			if provider == IntegrationTelegram {
				other = IntegrationMattermost
			}
			address := ChatLink{Provider: other, Instance: "new-instance", ChatID: "receiver"}
			leaving := address
			leaving.ConversationID, leaving.Generation = "room-a", "departing"
			f.links["room-b"], f.links["room-a"] = from, leaving
			choice := ConnectRoom{SessionID: "sandbox-b", ConversationID: "room-b", Name: "europa", Link: from}
			text, err := c.Confirmation(t.Context(), "owner", leaving, &choice, ChatDetach{})
			if err != nil || !strings.Contains(text, "himalia") || !strings.Contains(text, from.ProviderName()) {
				t.Fatalf("confirmation = %q, %v", text, err)
			}
			endpoint := func(want ChatLink) ChatDetach {
				return ChatDetach{Check: func(context.Context) error {
					if f.links[want.ConversationID] != want {
						return ErrConnectRoomChanged
					}
					return nil
				}, Unlink: func(context.Context) error {
					delete(f.links, want.ConversationID)
					return nil
				}}
			}
			old := connectDetacher(func(_ context.Context, owner string, link ChatLink) (ChatDetach, func(), error) {
				if owner != "owner" || link != from || len(f.acquired) != 0 {
					t.Fatalf("reserve = %q, %+v before gate order %v", owner, link, f.acquired)
				}
				return endpoint(from), func() {}, nil
			})
			c.Mattermost, c.Telegram = old, old
			room, err := c.Switch(t.Context(), ConnectRequest{Owner: "owner", Address: address, Target: choice, Current: leaving,
				Receive: endpoint(leaving), Insert: func(_ context.Context, selected conversation.Conversation) (string, error) {
					if len(f.links) != 0 || selected.Snapshot().EventSeq != 8 || selected.EventSeq != 10 ||
						!slices.Equal(f.acquired, []string{"sandbox-a", "sandbox-b"}) {
						t.Fatalf("cutover: old links=%+v, gates=%v, event=%d", f.links, f.acquired, selected.EventSeq)
					}
					ref := address
					ref.ConversationID, ref.Generation = selected.ID, "new"
					f.links[selected.ID] = ref
					return ref.Generation, nil
				}})
			if err != nil || room.ID != "room-b" || f.links[room.ID].Generation != "new" || f.rooms["room-a"].Status != conversation.StatusActive {
				t.Fatalf("switch = %+v, %v; links %+v", room, err, f.links)
			}
		})
	}
}

func TestChatSwitchRejectsStaleOrUnverifiedTransferAndReportsPartialFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    error
		replace bool
	}{
		{name: "stale confirmation", want: ErrConnectRoomChanged},
		{name: "old bot unavailable", want: ErrConnectOldChat},
		{name: "insert refused after detach", want: ErrConnectNoLink},
		{name: "lost ACK for exact generation", replace: true},
		{name: "lost ACK for a different generation", replace: true, want: ErrConnectUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newConnectFixture()
			old := ChatLink{Provider: IntegrationMattermost, Instance: "instance", ChatID: "old", ConversationID: "room-a", Generation: "approved"}
			f.links["room-a"] = old
			choice := ConnectRoom{SessionID: "sandbox-a", ConversationID: "room-a", Link: old}
			if tc.want == ErrConnectRoomChanged {
				old.Generation = "replacement"
				f.links["room-a"] = old
			}
			c.Mattermost = connectDetacher(func(context.Context, string, ChatLink) (ChatDetach, func(), error) {
				if tc.want == ErrConnectOldChat {
					return ChatDetach{}, nil, ErrConnectOldChat
				}
				return ChatDetach{Check: func(context.Context) error { return nil }, Unlink: func(context.Context) error {
					delete(f.links, "room-a")
					return nil
				}}, func() {}, nil
			})
			address := ChatLink{Provider: IntegrationTelegram, ChatID: "target", Instance: "bot"}
			_, err := c.Switch(t.Context(), ConnectRequest{Owner: "owner", Address: address, Target: choice,
				Receive: ChatDetach{Check: func(context.Context) error { return nil }},
				Insert: func(context.Context, conversation.Conversation) (string, error) {
					if tc.replace {
						link := address
						link.ConversationID, link.Generation = "room-a", "new"
						if tc.want != nil {
							link.Generation = "unexpected"
						}
						f.links["room-a"] = link
						return "new", ErrConnectUnconfirmed
					}
					return "new", errors.New("insert rejected")
				}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("switch error = %v, want %v", err, tc.want)
			}
			link := f.links["room-a"]
			if (tc.want == ErrConnectRoomChanged || tc.want == ErrConnectOldChat) && link != old ||
				tc.want == ErrConnectNoLink && link != (ChatLink{}) {
				t.Fatalf("switch changed an unexpected link: %+v", link)
			}
		})
	}
}

func TestConnectReportsUnlinkedAfterContinueExpires(t *testing.T) {
	f, connections := newConnectFixture()
	old := ChatLink{Provider: IntegrationMattermost, Instance: "server", ChatID: "previous",
		ConversationID: "room-a", Generation: "old-generation"}
	f.links[old.ConversationID] = old
	mutation, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var prepared bool
	var oldNotices []string
	connections.Mattermost = connectDetacher(func(context.Context, string, ChatLink) (ChatDetach, func(), error) {
		return ChatDetach{Check: func(context.Context) error { return nil }, Unlink: func(ctx context.Context) error {
			if ctx.Err() != nil {
				t.Fatal("Continue expired before the detach")
			}
			delete(f.links, old.ConversationID)
			cancel()
			return ConfirmChatDelete(ctx, context.Canceled, func(read context.Context) bool {
				return read.Err() == nil && f.links[old.ConversationID] == (ChatLink{})
			})
		}, Notice: func(ctx context.Context) {
			if ctx.Err() != nil || !prepared {
				t.Fatal("old-chat notice ran inside the mutation budget")
			}
			oldNotices = append(oldNotices, ChatTakenOver)
		}}, func() {}, nil
	})
	var screen ConnectScreen
	var notices []string
	address := ChatLink{Provider: IntegrationTelegram, Instance: "bot", ChatID: "receiving"}
	view := ConnectPresentation{
		Connections: connections, Owner: "owner",
		ReadLink: func(ctx context.Context) (ChatLink, error) { return ChatLink{}, ctx.Err() },
		Reset:    func(ChatLink) {},
		Render:   func(_ context.Context, _ ChatLink, next ConnectScreen) { screen = next },
		Notice: func(ctx context.Context, text string) {
			deadline, bounded := ctx.Deadline()
			if ctx.Err() != nil || !bounded || time.Until(deadline) > ChatCleanupTimeout {
				t.Fatal("the receiving chat did not get a fresh, bounded notice context")
			}
			notices = append(notices, text)
		},
		Apply: func(ctx context.Context, current ChatLink, target ConnectRoom) error {
			_, err := connections.Switch(ctx, ConnectRequest{Owner: "owner", Address: address, Current: current, Target: target,
				Receive: ChatDetach{Check: func(context.Context) error { return nil }}, Prepare: func(ctx context.Context) error {
					prepared = true
					return ctx.Err()
				},
				Insert: func(context.Context, conversation.Conversation) (string, error) {
					t.Fatal("the expired Continue attempted to insert a link")
					return "", nil
				}})
			return err
		},
	}
	view.Open(t.Context())
	screen.Rows[0].Action.Run(t.Context())
	if len(screen.Actions) != 2 || screen.Actions[0].Label != "Continue" {
		t.Fatalf("expected a takeover confirmation, got %+v", screen)
	}
	screen.Actions[0].Run(mutation)
	if !slices.Equal(oldNotices, []string{ChatTakenOver}) {
		t.Fatalf("old-chat notices = %q", oldNotices)
	}
	if !slices.Equal(notices, []string{"The selected session was left unlinked. Send connect to try again."}) ||
		len(f.links) != 0 || f.rooms[old.ConversationID].Status != conversation.StatusActive {
		t.Fatalf("cutover report = %q, links = %+v", notices, f.links)
	}
}

func TestConnectReportsRefusalWhenPickerRefreshExpires(t *testing.T) {
	_, connections := newConnectFixture()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads, notices := 0, 0
	view := ConnectPresentation{
		Connections: connections, Owner: "owner",
		ReadLink: func(ctx context.Context) (ChatLink, error) {
			reads++
			if reads == 3 {
				cancel() // The final link recheck loses the picker deadline.
			}
			return ChatLink{}, ctx.Err()
		},
		Reset: func(ChatLink) {},
		Apply: func(context.Context, ChatLink, ConnectRoom) error { return ErrConnectBusy },
		Render: func(context.Context, ChatLink, ConnectScreen) {
			t.Fatal("the expired picker was rendered")
		},
		Notice: func(ctx context.Context, text string) {
			if ctx.Err() != nil || text != "The other chat is busy. Try connect again." {
				t.Fatalf("invalid refusal: %q, %v", text, ctx.Err())
			}
			notices++
		},
	}
	view.apply(ctx, ChatLink{}, ConnectRoom{})
	if notices != 1 || ctx.Err() == nil {
		t.Fatalf("refresh deadline produced %d notices", notices)
	}
}

func TestInverseChatTransfersRefuseWithoutWaitingForRoomLocks(t *testing.T) {
	f, c := newConnectFixture()
	a := ChatLink{Provider: IntegrationMattermost, ConversationID: "room-a", Generation: "a"}
	b := ChatLink{Provider: IntegrationTelegram, ConversationID: "room-b", Generation: "b"}
	f.links["room-a"], f.links["room-b"] = a, b
	var rooms [2]sync.Mutex
	entered, attempts := make(chan struct{}, 2), make(chan struct{}, 2)
	try := make(chan struct{})
	detacher := func(i int) connectDetacher {
		return func(context.Context, string, ChatLink) (ChatDetach, func(), error) {
			if rooms[i].TryLock() {
				rooms[i].Unlock()
				return ChatDetach{}, nil, errors.New("the other room lock was released before the inverse transfer was checked")
			}
			return ChatDetach{}, nil, ErrConnectBusy
		}
	}
	c.Mattermost, c.Telegram = detacher(0), detacher(1)
	results := make(chan error, 2)
	transfer := func(index int, current, target ChatLink, sandbox string) {
		rooms[index].Lock()
		defer rooms[index].Unlock()
		entered <- struct{}{}
		<-try
		_, err := c.Switch(t.Context(), ConnectRequest{Owner: "owner", Current: current,
			Target: ConnectRoom{SessionID: sandbox, ConversationID: target.ConversationID, Link: target}})
		results <- err
		<-attempts
	}
	go transfer(0, a, b, "sandbox-b")
	go transfer(1, b, a, "sandbox-a")
	<-entered
	<-entered
	close(try)
	first, second := <-results, <-results
	close(attempts)
	if !errors.Is(first, ErrConnectBusy) || !errors.Is(second, ErrConnectBusy) || len(f.acquired) != 0 {
		t.Fatalf("inverse transfers = %v, %v, gates %v", first, second, f.acquired)
	}
}

type serialChatFence struct {
	*connectFixture
	gate sync.Mutex
}

func (f *serialChatFence) HoldSessionForConversation(context.Context, string, string) (func(), bool, error) {
	f.gate.Lock()
	return f.gate.Unlock, false, nil
}

func TestConcurrentUnlinkedChatsCannotBothTakeTheSameConversation(t *testing.T) {
	f, c := newConnectFixture()
	c.Fence = &serialChatFence{connectFixture: f}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, provider := range []ConversationIntegration{IntegrationMattermost, IntegrationTelegram} {
		go func() {
			<-start
			address := ChatLink{Provider: provider, Instance: "verified-bot", ChatID: "receiving-room"}
			_, err := c.Switch(t.Context(), ConnectRequest{Owner: "owner", Address: address,
				Target:  ConnectRoom{SessionID: "sandbox-a", ConversationID: "room-a"},
				Receive: ChatDetach{Check: func(context.Context) error { return nil }},
				Insert: func(_ context.Context, room conversation.Conversation) (string, error) {
					if f.links[room.ID] != (ChatLink{}) {
						return "", errors.New("the second adapter reached the insert")
					}
					link := address
					link.ConversationID, link.Generation = room.ID, "winner"
					f.links[room.ID] = link
					return link.Generation, nil
				}})
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrConnectRoomChanged) || len(f.links) != 1 {
		t.Fatalf("concurrent connects = %v, %v; stored links = %+v", first, second, f.links)
	}
}

func TestContinueChecksCloseUnderGateBeforeEitherDetach(t *testing.T) {
	f, c := newConnectFixture()
	current := ChatLink{IntegrationMattermost, "server", "here", "room-a", "local"}
	occupied := ChatLink{IntegrationTelegram, "bot", "there", "room-b", "other"}
	f.links["room-a"], f.links["room-b"] = current, occupied
	target := ConnectRoom{SessionID: "sandbox-b", ConversationID: "room-b", Name: "europa", Link: occupied}
	endpoint := ChatDetach{Check: func(context.Context) error { return nil }, Unlink: func(context.Context) error { t.Fatal("detached during close"); return nil }}
	text, err := c.Confirmation(t.Context(), "owner", current, &target, endpoint)
	if err != nil || !strings.Contains(text, "another chat") {
		t.Fatalf("confirmation: %q, %v", text, err)
	}
	c.Telegram = connectDetacher(func(context.Context, string, ChatLink) (ChatDetach, func(), error) {
		return endpoint, func() {}, nil
	})
	f.closes = []terminal.CloseOperation{{OwnerID: "owner", SessionID: "sandbox-a", State: terminal.CloseQuestion}}
	_, err = c.Switch(t.Context(), ConnectRequest{Owner: "owner", Address: current.address(), Current: current, Target: target, Receive: endpoint})
	if !errors.Is(err, ErrLinkFinishing) || len(f.acquired) != 2 {
		t.Fatalf("Continue: %v, gates=%v", err, f.acquired)
	}

	f.closes = nil
	f.sandboxes[0].Status = session.StateDeleted
	room := f.rooms[current.ConversationID]
	room.Unpublished, room.Outbox = 0, nil
	f.rooms[current.ConversationID] = room
	endpoint.Checkpoint = func(context.Context) (delivery.Checkpoint, error) {
		return delivery.Checkpoint{Generation: current.Generation, Seeded: true, Seq: room.EventSeq}, nil
	}
	retry := func() {
		t.Helper()
		f.acquired = nil
		_, err := c.Switch(t.Context(), ConnectRequest{Owner: "owner", Address: current.address(), Current: current, Target: target, Receive: endpoint})
		if !errors.Is(err, ErrConnectRoomChanged) || len(f.acquired) != 2 {
			t.Fatalf("unwarned Continue: %v, gates=%v", err, f.acquired)
		}
	}
	retry()
	text, err = c.Confirmation(t.Context(), "owner", current, &target, endpoint)
	if err != nil || !strings.Contains(text, DeletedSandboxNotice) {
		t.Fatalf("warning: %q, %v", text, err)
	}
	current.Generation = "replacement"
	f.links[current.ConversationID] = current
	retry()
}

func (s *connectFixture) OpenChatConversations(context.Context, string, []string) ([]conversation.Conversation, error) {
	var rooms []conversation.Conversation
	for _, room := range s.rooms {
		rooms = append(rooms, room)
	}
	return rooms, nil
}
func (s *connectFixture) ChatProfileNames(context.Context, string, []string) (map[string]string, error) {
	return nil, nil
}
