package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

// Captured from Legacy at e96fe794: pairToolCard/pairRunningFooter,
// turnSummaryAttachment/pairTurnSummary, pairRenderer.compact,
// and syncPairActivity/CurrentCcSession. These same inputs go to the V1
// renderers below. ActiveAt is a wall-clock value and is checked at dispatch.
func TestLegacyCardsAndPresenceGoldens(t *testing.T) {
	var golden struct {
		Cards []struct {
			Name, Kind, Agent, Role string
			Data                    map[string]any
			At, Clock               time.Time
			Card                    outputCard
		}
		Presence []struct {
			Name, Primary, Peer     string
			PrimaryTasks, PeerTasks []string
			Indicator               ccSessionStatus
		}
	}
	raw, err := os.ReadFile("testdata/legacy_cards_presence.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, tc := range golden.Cards {
		t.Run(tc.Name, func(t *testing.T) {
			event := conversation.Event{Type: tc.Kind, Agent: tc.Agent, Role: conversation.Role(tc.Role), Data: tc.Data, At: tc.At, Full: true}
			var got outputCard
			switch tc.Kind {
			case conversation.EventAgentTool:
				phase := eventText(event, "phase")
				card := toolCard(event, phase, eventText(event, "name"), eventText(event, "input"))
				if phase == "started" {
					card.Footer = newToolClock(event, "").footer(tc.Clock)
				}
				got = card.fit(16_383, false)
			case conversation.EventAgentTurn:
				got = turnCard(event)
			case conversation.EventAgentCompact:
				posts := make(chan post, 1)
				server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
					var p post
					if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
						t.Error(err)
						out.WriteHeader(http.StatusBadRequest)
						return
					}
					posts <- p
					p.ID = "posted"
					_ = json.NewEncoder(out).Encode(p)
				}))
				defer server.Close()
				worker := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
				sender := testEventSender(worker, "channel")
				room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
					{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5"}},
					{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}},
				}}
				if result := sender.SendEvent(t.Context(), room, event); result.Outcome != delivery.Delivered {
					t.Fatalf("compaction was not delivered: %+v", result)
				}
				got = decodeBudgetTestCard(t, inboundReceive(t, posts))
			default:
				t.Fatalf("unknown fixture type %s", tc.Kind)
			}
			if !reflect.DeepEqual(got, tc.Card) {
				t.Fatalf("V1 attachment = %+v\nLegacy attachment = %+v", got, tc.Card)
			}
		})
	}
	for _, tc := range golden.Presence {
		t.Run(tc.Name, func(t *testing.T) {
			snapshot := conversation.Snapshot{Status: "active", CreatedAt: time.UnixMilli(tc.Indicator.Since), Participants: []conversation.ParticipantSnapshot{
				{Role: conversation.Primary, State: conversation.AgentState(tc.Primary), BackgroundTasks: tc.PrimaryTasks},
				{Role: conversation.Peer, State: conversation.AgentState(tc.Peer), BackgroundTasks: tc.PeerTasks},
			}}
			if got := visibleCcSession(snapshot); got != tc.Indicator {
				t.Fatalf("V1 indicator = %+v, Legacy indicator = %+v", got, tc.Indicator)
			}
		})
	}
}

func TestCompactOccurrenceIsSuppressedOnlyAfterDeliveryPerRole(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if requests.Add(1) == 1 {
			out.WriteHeader(http.StatusForbidden)
			return
		}
		var p post
		if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
			t.Error(err)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		p.ID = "posted"
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	worker := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(worker, "channel")
	room := conversation.Conversation{ID: "room"}
	event := conversation.Event{Type: conversation.EventAgentCompact, Agent: "codex", Role: conversation.Primary, Data: map[string]any{
		"trigger": "manual", "occurrence_id": "same-occurrence",
	}}
	for _, step := range []struct {
		role conversation.Role
		want delivery.Outcome
	}{
		{conversation.Primary, delivery.Refused},
		{conversation.Primary, delivery.Delivered},
		{conversation.Primary, delivery.Ignored},
		{conversation.Peer, delivery.Delivered},
		{conversation.Peer, delivery.Ignored},
	} {
		event.Role = step.role
		if got := sender.SendEvent(t.Context(), room, event); got.Outcome != step.want {
			t.Fatalf("%s outcome = %+v, want %v", step.role, got, step.want)
		}
	}
}

func TestCcSessionShowsIdleBackgroundAndConfirmedClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	writes := make(chan ccSession, 4)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/api/v4/channels/channel" {
			_, _ = out.Write([]byte(`{"id":"channel","cc_session":null}`))
			return
		}
		var patch map[string]ccSession
		if req.Method != http.MethodPut || req.URL.Path != "/api/v4/channels/channel/patch" ||
			json.NewDecoder(req.Body).Decode(&patch) != nil || len(patch) != 1 {
			t.Error("expected exactly one cc_session channel patch")
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		writes <- patch["cc_session"]
	}))
	defer server.Close()
	var mode channelHeaderSetting
	initial := conversation.Snapshot{
		ID: "room", Status: "active", CreatedAt: time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC),
		Participants: []conversation.ParticipantSnapshot{{Role: conversation.Primary, State: conversation.AgentReady}, {Role: conversation.Peer, State: conversation.AgentReady}},
	}
	var mu sync.Mutex
	current := initial
	presence := &roomPresence{
		client: newClient(server.URL, "bot"), channelID: "channel", logger: slog.Default(),
		pacer: delivery.NewPacer(0, nil), wake: make(chan struct{}, 1),
		checkLink:  func(context.Context) error { return nil },
		headerMode: func() channelHeaderPolicy { return mode.current(ctx, credentials.ChannelHeaderOff) },
		observe: func(context.Context) (conversation.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			return current, nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		presence.run(ctx, initial)
	}()
	defer func() { cancel(); <-done }()
	expect := func(active, working bool) ccSession {
		t.Helper()
		got := inboundReceive(t, writes)
		if got.Active != active || got.Working != working || (active && (got.Bot != "codex-v2" || got.Since != initial.CreatedAt.UnixMilli() || got.ActiveAt == 0)) {
			t.Fatalf("incorrect indicator: %+v", got)
		}
		return got
	}
	expect(true, false)
	update := func(status string, tasks []string) {
		mu.Lock()
		current.Status = status
		current.StateSeq++
		// The observer may still have the previous snapshot in its mailbox.
		current.Participants = append([]conversation.ParticipantSnapshot(nil), current.Participants...)
		current.Participants[1].BackgroundTasks = tasks
		mu.Unlock()
		publishPresence(presence.wake, struct{}{})
	}
	update("active", []string{"running after the turn"})
	expect(true, true)
	update("active", nil)
	expect(true, false)
	update("stopped", nil)
	if got := expect(false, false); got != (ccSession{}) {
		t.Fatalf("clear carried old identity: %+v", got)
	}
	inboundReceive(t, done)
}

func TestCcSessionRejectsRelinkAtDispatch(t *testing.T) {
	checks := 0
	presence := roomPresence{
		pacer: delivery.NewPacer(0, nil),
		checkLink: func(context.Context) error {
			checks++
			if checks == 2 {
				return delivery.ErrLinkChanged
			}
			return nil
		},
	}
	if err := presence.patchCcSession(t.Context(), ccSession{}); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("stale indicator patch returned %v", err)
	}
}

func TestToolCodeDoesNotCloseItsFencesOrMentionAnyone(t *testing.T) {
	const unsafe = "```\n@channel\n`````"
	card := toolCard(conversation.Event{Data: map[string]any{"output": unsafe}}, "completed", "shell", toolCodeText.Replace(unsafe)).fit(82, false)
	if strings.Count(card.Text, "```") != 4 || strings.Contains(card.Text, "@channel") || !strings.HasSuffix(card.Text, "\n```") {
		t.Fatalf("tool escaped its code fences: %q", card.Text)
	}
}
