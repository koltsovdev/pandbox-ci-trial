package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

type presenceTestConversations struct{ reconnectConversations }

func (*presenceTestConversations) WatchEvents(context.Context, string, string) (<-chan struct{}, error) {
	return make(chan struct{}), nil
}

func TestLinkedRoomPresenceRejectsReplacedLink(t *testing.T) {
	const server = "https://chat.example"
	link := Link{Instance: linkScope(server), ChannelID: "linked-channel", ConversationID: "original-room"}
	checkpoint := delivery.Checkpoint{Generation: "original", Seq: 1, Seeded: true}
	links := &replayLinkStore{link: link, cursor: checkpoint}
	source := &presenceTestConversations{}
	service := New(Dependencies{Links: links, Conversations: source})
	worker := connectMembershipTestWorker(t, service, server)
	presence := worker.newRoomPresence(source, roomCheckpoints{store: links, link: link}, checkpoint.Generation)
	observed, err := presence.observe(t.Context())
	if err != nil || observed.ID != link.ConversationID {
		t.Fatalf("current room not observed: %+v, %v", observed, err)
	}
	links.cursor.Seq++
	if _, err := presence.observe(t.Context()); err != nil {
		t.Fatalf("cursor advance invalidated the live observer: %v", err)
	}
	links.cursor.Generation = "replacement"
	if _, err := presence.observe(t.Context()); !errors.Is(err, delivery.ErrLinkChanged) || len(source.lookups) != 2 {
		t.Fatalf("replaced link still observed: %v, lookups=%v", err, source.lookups)
	}
}

func TestMattermostDecorationWaitsForOutputCheckpoint(t *testing.T) {
	recovery := &outputRecovery{}
	checks, writes := 0, 0
	blockOnCheck := false
	presence := roomPresence{
		recovery: recovery,
		pacer:    delivery.NewPacer(0, nil),
		checkLink: func(context.Context) error {
			checks++
			if blockOnCheck {
				recovery.blocked.Store(&blockedOutput{seq: 42})
			}
			return nil
		},
	}
	write := func(context.Context) error {
		writes++
		return nil
	}
	recovery.blocked.Store(&blockedOutput{seq: 42})
	if err := presence.writeDecoration(t.Context(), write); !errors.Is(err, errDecorationPaused) || checks != 0 || writes != 0 {
		t.Fatalf("blocked chat entered the pacer: checks=%d writes=%d err=%v", checks, writes, err)
	}
	recovery.blocked.Store(nil)
	blockOnCheck = true
	if err := presence.writeDecoration(t.Context(), write); !errors.Is(err, errDecorationPaused) || checks != 1 || writes != 0 {
		t.Fatalf("chat blocked during authorization still wrote: checks=%d writes=%d err=%v", checks, writes, err)
	}
	recovery.blocked.Store(nil)
	blockOnCheck = false
	if err := presence.writeDecoration(t.Context(), write); err != nil || writes != 1 {
		t.Fatalf("decoration did not resume: writes=%d err=%v", writes, err)
	}
}

func TestChannelHeaderSettingCancelsOnlyPreviousMode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var settings channelHeaderSetting
	first := settings.current(ctx, "")
	if first.mode != credentials.ChannelHeaderOff {
		t.Fatalf("initial mode: %+v", first)
	}
	if settings.update(ctx, "", credentials.ChannelHeaderOff) || first.ctx.Err() != nil {
		t.Fatal("setting the same effective mode canceled its context")
	}
	if !settings.update(ctx, "", credentials.ChannelHeaderFull) {
		t.Fatal("did not observe mode change")
	}
	second := settings.current(ctx, "")
	if second.mode != credentials.ChannelHeaderFull || second.generation <= first.generation || first.ctx.Err() == nil || ctx.Err() != nil {
		t.Fatalf("mode change was not isolated to the old generation: %+v", second)
	}
	cancel()
	if second.ctx.Err() == nil {
		t.Fatal("stopping the worker left its header policy live")
	}
}

func TestRoomPresenceLiveWakeKeepsTypingIndependentFromHeader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	headerStarted := make(chan struct{})
	headerCanceled := make(chan struct{})
	typingSent := make(chan struct{}, 1)
	var headerWrites atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v4/channels/channel":
			json.NewEncoder(out).Encode(channel{ID: "channel", Header: "manual"})
		case "/api/v4/channels/channel/patch":
			var fields map[string]json.RawMessage
			if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
				t.Errorf("invalid channel patch: %v", err)
				return
			}
			if fields["header"] == nil {
				return
			}
			if headerWrites.Add(1) == 1 {
				close(headerStarted)
				<-req.Context().Done()
				close(headerCanceled)
			}
		case "/api/v4/users/bot/typing":
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || req.Method != http.MethodPost || len(body) != 1 || body["channel_id"] != "channel" {
				t.Errorf("typing request: %s %v %v", req.Method, body, err)
			}
			select {
			case typingSent <- struct{}{}:
			default:
			}
		default:
			t.Errorf("unexpected request %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	defer cancel()
	var mode channelHeaderSetting
	var mu sync.Mutex
	snapshot := headerTestSnapshot()
	waiters := make(chan chan struct{}, 4)
	var released atomic.Int64
	var registrations, observations atomic.Int64
	presence := roomPresence{
		channelID: "channel", botID: "bot", client: newClient(server.URL, "token"), logger: slog.Default(),
		pacer:      delivery.NewPacer(0, nil),
		checkLink:  func(context.Context) error { return nil },
		headerMode: func() channelHeaderPolicy { return mode.current(ctx, credentials.ChannelHeaderFull) },
		observe: func(context.Context) (conversation.Snapshot, error) {
			observations.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return snapshot, nil
		},
		watchEvents: func(ctx context.Context) (<-chan struct{}, error) {
			if registrations.Add(1) == 2 && observations.Load() != 1 {
				t.Error("read state before renewing the live waiter")
			}
			wake := make(chan struct{})
			select {
			case waiters <- wake:
				return wake, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		releaseWaiter: func(<-chan struct{}) { released.Add(1) },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		presence.run(ctx, conversation.Snapshot{})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	wake := inboundReceive(t, waiters)
	inboundReceive(t, headerStarted)
	// A real wake is independent of any in-flight channel write or post.
	mu.Lock()
	snapshot = headerTestSnapshot()
	snapshot.StateSeq = 3
	snapshot.Participants[0].State = conversation.AgentWorking
	snapshot.Participants[0].Stream = &conversation.StreamHealth{State: conversation.StreamAttached}
	snapshot.Participants[0].Turn = &conversation.TurnSnapshot{ID: "peer-turn", Kind: "user"}
	mu.Unlock()
	close(wake)
	inboundReceive(t, waiters)
	inboundReceive(t, typingSent)
	mode.update(ctx, credentials.ChannelHeaderFull, credentials.ChannelHeaderOff)
	inboundReceive(t, headerCanceled)
	cancel()
	inboundReceive(t, done)
	if released.Load() != 2 || headerWrites.Load() != 1 {
		t.Fatalf("shutdown: released=%d, writes=%d", released.Load(), headerWrites.Load())
	}
}
