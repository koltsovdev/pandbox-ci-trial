package telegram

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func toolEvent(seq uint64, phase string) conversation.Event {
	return conversation.Event{Seq: seq, Type: conversation.EventAgentTool, Agent: "codex",
		Role: conversation.Primary, ExecutionID: "execution", TurnID: "turn", Generation: 1,
		Full: true, Data: map[string]any{"tool_id": "tool", "phase": phase, "name": "shell"}}
}

func TestTelegramToolCompletionEditsOnlyConfirmedExactCard(t *testing.T) {
	for _, scenario := range []string{"edit confirmed", "edit refused", "payload refused", "edit unconfirmed", "wrong edit target", "different generation", "start absent", "already edited"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := toolEvent(1, "started")
				start.Data["input"] = strings.Repeat("🛠", 750) + " @owner"
				done := toolEvent(2, "completed")
				done.Data["input"], done.Data["output"], done.Data["input_recovered"] = "recovered prefix", "output", true
				if scenario == "different generation" {
					done.Generation++
				}
				f := setupChatFixture(t, start, done)
				if scenario == "start absent" {
					f.links.seq.Store(1)
				}
				w := f.worker
				var edits int
				w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/editMessageText") {
						return f.request(req)
					}
					edits++
					var body struct {
						ChatID int64  `json:"chat_id"`
						ID     int64  `json:"message_id"`
						Text   string `json:"text"`
					}
					err := json.NewDecoder(req.Body).Decode(&body)
					if err != nil || body.ChatID != testGroup || body.ID != 1 || !strings.Contains(body.Text, "Working…\n\nTools · 1") ||
						strings.Contains(body.Text, "Running") || strings.Contains(body.Text, "recovered prefix") ||
						strings.Contains(body.Text, "output") || textWidth(body.Text) > textLimit || f.links.seq.Load() != 1 {
						t.Errorf("edit used the wrong card or input, decode error %v", err)
					}
					switch scenario {
					case "edit refused":
						return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
					case "payload refused":
						if edits == 1 {
							return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: could not parse payload"})
						}
					case "edit unconfirmed":
						if edits == 1 {
							return nil, errors.New("lost acknowledgement")
						}
					case "wrong edit target":
						if edits == 1 {
							return botOK(message{ID: body.ID + 1, Chat: chat{ID: body.ChatID}})
						}
					case "already edited":
						return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": notModifiedDescription})
					}
					return botOK(message{ID: body.ID, Chat: chat{ID: body.ChatID}})
				})
				w.checkLinkedChat(testGroup)
				<-w.room(testGroup).output.Reader.Done
				wantPosts, wantEdits, wantSeq := 1, 1, uint64(2)
				switch scenario {
				case "edit refused":
					wantPosts = 2
				case "edit unconfirmed", "wrong edit target", "payload refused":
					wantEdits = 2
				case "different generation":
					wantPosts, wantEdits = 2, 1
				case "start absent":
					wantEdits = 0
				}
				posts := f.count("Working…", testGroup) + f.count("Tool completed", testGroup)
				if posts != wantPosts || edits != wantEdits || f.links.seq.Load() != wantSeq {
					t.Fatalf("tool cards=%d edits=%d checkpoint=%d", posts, edits, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramTurnCompactionAndThinkingUseFullCardBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thinking := strings.Repeat("🛠", 2100)
		f := setupChatFixture(t,
			conversation.Event{Seq: 1, Type: conversation.EventAgentTurn, Role: conversation.Primary,
				Data: map[string]any{"phase": "completed", "status": "completed", "duration_ms": int64(2300),
					"usage": bson.D{{Key: "input_tokens", Value: int64(12)}}, "usage_incomplete": bson.A{"output_tokens"}}},
			conversation.Event{Seq: 2, Type: conversation.EventAgentCompact, Role: conversation.Primary,
				Data: map[string]any{"trigger": "auto", "before_tokens": int64(120), "after_tokens": int32(10)}},
			conversation.Event{Seq: 3, Type: conversation.EventAgentReasoning, Role: conversation.Peer,
				Full: true, Data: map[string]any{"text": thinking, "arguments_json": "unexposed"}},
		)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
		})
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 4 || f.links.seq.Load() != 3 {
			t.Fatalf("cards or checkpoint missing: %d posts, seq %d", len(f.posted), f.links.seq.Load())
		}
		for i, want := range [][]string{
			{"Primary", "Done", "Execution time: 2.3s", "Input Total: 12", "Output Total: unknown"},
			{"Context compacted", "Trigger: auto", "Before: 120. After: 10."},
			{"Peer", "Thinking", "🛠"},
			{"Peer", "Thinking", "🛠"},
		} {
			card := f.posted[i]
			if card.Preview == nil || !card.Preview.Disabled || !utf8.ValidString(card.Text) || textWidth(card.Text) > textLimit ||
				strings.Contains(card.Text, "unexposed") {
				t.Fatalf("invalid rendered card %d", i)
			}
			for _, piece := range want {
				if !strings.Contains(card.Text, piece) {
					t.Fatalf("card %d missing %q", i, piece)
				}
			}
		}
		if got := textWidth(f.posted[2].Text); got < (thinkingTextLimit-activityFooterWidth)-2 {
			t.Fatalf("Thinking used the short view budget (%d units)", got)
		}
		var rendered strings.Builder
		for _, card := range f.posted[2:] {
			_, body, _ := strings.Cut(card.Text, "\n\nThinking\n\n")
			rendered.WriteString(body)
		}
		if rendered.String() != thinking {
			t.Fatal("Thinking rollover lost text")
		}
	})
}

func TestTelegramEditNoOpRequiresExactProviderRefusal(t *testing.T) {
	for _, tc := range []struct {
		method, description string
		want                error
	}{
		{"editMessageText", notModifiedDescription, errMessageNotModified},
		{"editMessageText", notModifiedDescription + ": unrelated detail", apiRefusal{code: 400}},
		{"sendMessage", notModifiedDescription, apiRefusal{code: 400}},
	} {
		c := newClient(botToken)
		c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": tc.description})
		})
		var result message
		if err := c.call(t.Context(), tc.method, struct{}{}, &result); !errors.Is(err, tc.want) {
			t.Errorf("unexpected result for %s: %v", tc.method, err)
		}
	}
}

func testOutputSink(f *chatFixture) *outputSink {
	return &outputSink{worker: f.worker, room: f.worker.room(testGroup), link: f.links.link,
		generation: *f.links.generation.Load(), marks: &deliveryMarks{}}
}

func testReader(f *chatFixture, sink delivery.Sink) delivery.Reader {
	return delivery.Reader{OwnerID: f.worker.owner, ConversationID: f.links.link.ConversationID,
		Source: f.source, Checkpoints: linkCheckpoints{store: f.links, link: f.links.link}, Sink: sink}
}
