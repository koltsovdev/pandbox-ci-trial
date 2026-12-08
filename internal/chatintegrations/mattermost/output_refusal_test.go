package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestMattermostReplaySettlesARefusalOnlyAfterItsNotice(t *testing.T) {
	for _, scenario := range []string{"missing root", "expired edit", "four refusals", "marker found", "history failed", "root read failed", "authority lost", "restart after notice", "unrelated tool root", "old tool root"} {
		t.Run(scenario, func(t *testing.T) {
			checkReplayRefusal(t, scenario)
		})
	}
}

func checkReplayRefusal(t *testing.T, scenario string) {
	t.Helper()
	link := Link{Instance: "instance", ChannelID: "room", ConversationID: "talk"}
	store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
	current := noticePair()
	current.ID, current.Status, current.EventSeq = link.ConversationID, conversation.StatusStopped, 2
	mismatchedToolRoot := scenario == "unrelated tool root" || scenario == "old tool root"
	head := threadText(conversation.Peer, "blocked output")
	head.Seq = 1
	if scenario == "expired edit" || mismatchedToolRoot {
		head = conversation.Event{Seq: 1, Type: conversation.EventAgentTool, Role: conversation.Peer, TurnID: "turn",
			Data: map[string]any{"phase": "completed", "tool_id": "invocation", "name": "Read"}}
	}
	next := threadText(conversation.Primary, "next answer")
	if mismatchedToolRoot {
		head.Generation, head.ExecutionID = 1, "execution"
		next.Role = conversation.Peer
	}
	next.Seq = 2
	source := &restartConversations{current: current, events: []conversation.Event{head, next}}
	var original, notice post
	var attempts, notices, following int
	var rootReads int
	client := newClient("https://mattermost.invalid", "bot")
	client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v4/channels/room/posts":
			if req.URL.Query().Get("before") != "" {
				return receiptResponse(t, receiptPage()), nil
			}
			switch scenario {
			case "marker found":
				return receiptResponse(t, receiptPage(original)), nil
			case "history failed":
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			if notice.ID != "" {
				return receiptResponse(t, receiptPage(notice)), nil
			}
			if mismatchedToolRoot {
				key := toolCardKey{ConversationID: current.ID, Role: head.Role, Turn: anchorplacement.Turn{ID: head.TurnID, ExecutionID: head.ExecutionID, Generation: head.Generation}, ID: "invocation"}
				card := post{ID: "tool", ChannelID: "room", UserID: "bot", RootID: "root",
					Props: map[string]any{toolInvocationProp: key.invocationMarker("link")}}
				return receiptResponse(t, receiptPage(card)), nil
			}
			return receiptResponse(t, receiptPage()), nil
		case "/api/v4/posts/root":
			if mismatchedToolRoot {
				rootReads++
				if rootReads == 1 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				props := map[string]any{threadConversationProp: current.ID, threadRoleProp: "peer", threadGenerationProp: "link"}
				if scenario == "unrelated tool root" {
					props[threadRoleProp] = "primary"
				} else {
					props[threadGenerationProp] = "old-link"
				}
				if rootReads == 2 {
					// A malformed role makes even a generation mismatch inconclusive.
					props[threadRoleProp] = map[string]string{"role": "primary"}
				}
				return receiptResponse(t, post{ID: "root", UserID: "bot", ChannelID: "room", Props: props}), nil
			}
			if scenario == "root read failed" {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return refusalResponse(http.StatusNotFound, missingPostError), nil
		case "/api/v4/posts/tool":
			return receiptResponse(t, post{ID: "tool", ChannelID: "room", UserID: "bot", RootID: "root"}), nil
		case "/api/v4/posts/tool/patch", "/api/v4/posts":
			var p post
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Fatal(err)
			}
			if mismatchedToolRoot && (req.Method != http.MethodPost || p.RootID == "root") {
				t.Fatalf("wrote to the rejected tool thread: %s %+v", req.Method, p)
			}
			switch {
			case strings.Contains(p.Message, "could not confirm delivery"):
				notices++
				if p.PendingPostID == "" || p.PendingPostID == original.PendingPostID || store.cursor.Seq != 0 {
					t.Fatalf("notice reused the original write or advanced before ACK: %+v", p)
				}
				p.ID, p.UserID = "notice", "bot"
				notice = p
				return nil, errors.New("notice ACK lost")
			case strings.Contains(p.Message, "next answer"):
				following++
				if store.cursor.Seq != 1 {
					t.Fatalf("later event sent before confirmed notice: cursor=%+v", store.cursor)
				}
				p.ID = "next"
				return receiptResponse(t, p), nil
			case mismatchedToolRoot && strings.HasSuffix(p.Message, "Working…"):
				if p.RootID != "" || store.cursor.Seq != 1 {
					t.Fatalf("new anchor was published before the notice settled: %+v", p)
				}
				p.ID = "fresh-root"
				return receiptResponse(t, p), nil
			}
			attempts++
			if attempts == 1 {
				p.ID, p.UserID = "first", "bot"
				original = p
				return nil, errors.New("original ACK lost")
			}
			if p.PendingPostID != original.PendingPostID || p.RootID != original.RootID || p.Message != original.Message {
				t.Fatalf("retry changed the uncertain original: %+v", p)
			}
			appID := invalidRootError
			if scenario == "expired edit" {
				appID = postEditTimeLimitError
			} else if scenario == "four refusals" {
				appID = "custom.reject"
			}
			return refusalResponse(http.StatusBadRequest, appID), nil
		default:
			t.Fatalf("unexpected Mattermost call %s %s", req.Method, req.URL.Path)
			return nil, errors.New("unexpected call")
		}
	})
	w := &worker{ctx: t.Context(), client: client, service: New(Dependencies{}), config: credentials.MattermostConfig{BotID: "bot"}}
	sender := testEventSender(w, "room")
	sender.generation = "link"
	if scenario == "authority lost" {
		sender.checkLink = func(ctx context.Context) error {
			if attempts != 0 {
				return errRoomAccessDenied
			}
			return ctx.Err()
		}
	}
	sender.setAnchor(conversation.Peer, "root")
	if scenario == "expired edit" {
		key := toolCardKey{ConversationID: current.ID, Role: conversation.Peer, Turn: anchorplacement.Turn{ID: "turn"}, ID: "invocation"}
		sender.toolPosts = map[toolCardKey]*toolCardPost{key: {
			post: post{ID: "tool", RootID: "root"}, identity: w.answerIdentity(current, head), clock: &toolClock{},
		}}
	}
	writes := &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt), threadRoots: make(map[deliveryWriteKey]replayThread)}
	sink := replaySink{eventSender: &sender, writes: writes, key: deliveryWriteKey{link: link, generation: "link", botID: "bot"}}
	replay := delivery.Reader{ConversationID: current.ID, Source: source, Checkpoints: roomCheckpoints{store: store, link: link}, Sink: sink}
	run := func() error { return replay.Run(t.Context(), store.cursor) }
	blocked := func() {
		t.Helper()
		var result *delivery.Blocked
		if err := run(); !errors.As(err, &result) || result.Seq != 1 || store.cursor.Seq != 0 || following != 0 {
			t.Fatalf("unexpected cutoff: %v, cursor=%+v, following=%d", err, store.cursor, following)
		}
	}
	blocked() // original write lost its ACK, or the tool root read failed
	switch scenario {
	case "unrelated tool root", "old tool root":
		blocked() // malformed identity cannot authorize a notice
		if notices != 0 || attempts != 0 {
			t.Fatalf("inconclusive reads triggered a write: posts=%d notices=%d", attempts, notices)
		}
	case "history failed", "root read failed", "authority lost":
		blocked()
		if notices != 0 || (scenario != "root read failed" && attempts != 1) {
			t.Fatalf("unreadable history fell back: attempts=%d notices=%d", attempts, notices)
		}
		return
	case "marker found":
		if err := run(); err != nil || attempts != 1 || following != 1 || notices != 0 || store.cursor.Seq != 2 {
			t.Fatalf("original marker was not credited: %v, attempts=%d notices=%d following=%d", err, attempts, notices, following)
		}
		return
	case "four refusals":
		for range contentRefusalLimit - 1 {
			blocked()
			if notices != 0 {
				t.Fatal("notice posted before four matching refusals")
			}
		}
	}
	blocked() // even the notice's lost ACK leaves the cursor at the head
	if notices != 1 {
		t.Fatalf("got %d notices, want exactly one", notices)
	}
	if mismatchedToolRoot && (rootReads != 3 || attempts != 0 || notice.RootID != "" || notice.Props["override_username"] != nil) {
		t.Fatalf("mismatch did not produce one neutral room notice: rootReads=%d posts=%d notice=%+v", rootReads, attempts, notice)
	}
	if scenario == "restart after notice" {
		fresh := testEventSender(w, "room")
		sink.eventSender = &fresh
		sink.writes = &replayWrites{recovering: true, receipts: make(map[deliveryWriteKey]*postReceipt),
			threadRoots: make(map[deliveryWriteKey]replayThread)}
		replay.Sink = sink
	}
	before := attempts
	if err := run(); err != nil || attempts != before || notices != 1 || following != 1 || store.cursor.Seq != 2 {
		t.Fatalf("notice read-back did not release the next event: %v attempts=%d notices=%d following=%d cursor=%d",
			err, attempts, notices, following, store.cursor.Seq)
	}
}

func TestMattermostReportsOneBlockPerSequenceAndClass(t *testing.T) {
	f, w, room := newRoomSettingsFixture(t, true)
	var log bytes.Buffer
	w.service.deps.Logger = slog.New(slog.NewTextHandler(&log, nil))
	link := f.link.link
	generation, err := w.roomGeneration(t.Context(), room, link)
	if err != nil {
		t.Fatal(err)
	}
	recovery := w.recoveryFor(link, generation, w.boundUser())
	room.outputRecovery.Store(recovery)
	refusal := &delivery.Blocked{Seq: 7, Outcome: delivery.Unconfirmed, Err: postContentRefusal{error: statusError(http.StatusBadRequest)}}
	provider := &delivery.Blocked{Seq: 7, Outcome: delivery.Unconfirmed, Err: statusError(http.StatusServiceUnavailable)}
	for _, blocked := range []*delivery.Blocked{refusal, refusal, provider, refusal} {
		recovery.recordBlocked(w, blocked)
	}
	if text := log.String(); strings.Count(text, `class="content refusal"`) != 1 || strings.Count(text, `class="provider failure"`) != 1 {
		t.Fatalf("unexpected block log: %s", text)
	}
	if !w.status(t.Context(), room, link) || !strings.Contains(strings.Join(f.messages(), "\n"), "Chat delivery is delayed at conversation event 7") {
		t.Fatalf("status did not show delayed delivery: %v", f.messages())
	}
	recovery.checkpoint(t.Context(), nil, 7)
	if recovery.blocked.Load() != nil || !w.status(t.Context(), room, link) {
		t.Fatal("confirmed checkpoint did not clear the blocked delivery state")
	}
	if messages := f.messages(); strings.Contains(messages[len(messages)-1], "Chat delivery is delayed") {
		t.Fatalf("status still reports an already settled block: %v", messages)
	}
}

func refusalResponse(status int, appID string) *http.Response {
	payload, _ := json.Marshal(map[string]string{"id": appID})
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(payload)))}
}
