package telegram

import (
	"context"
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

func planEvent(seq uint64, role conversation.Role, turn string, items ...conversation.PlanItem) conversation.Event {
	if items == nil {
		items = []conversation.PlanItem{}
	}
	return conversation.Event{ConversationID: "conversation", Seq: seq, Type: conversation.EventAgentTodo, Agent: "codex",
		Role: role, ExecutionID: "exec-" + string(role), TurnID: turn, Generation: 1, Full: true,
		Data: map[string]any{"items": items}}
}

func planTurnEvent(seq uint64, turn, phase string) conversation.Event {
	event := planEvent(seq, conversation.Primary, turn)
	event.Type = conversation.EventAgentTurn
	event.Data = map[string]any{"phase": phase, "status": "completed"}
	return event
}

type cardEditRequest struct {
	ChatID  int64       `json:"chat_id"`
	ID      int64       `json:"message_id"`
	Text    string      `json:"text"`
	Preview linkPreview `json:"link_preview_options"`
}

func trackCardEdits(t *testing.T, f *chatFixture, respond func(cardEditRequest) (*http.Response, error)) *[]cardEditRequest {
	t.Helper()
	var edits []cardEditRequest
	f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/editMessageText") {
			return f.request(req)
		}
		var input cardEditRequest
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.ChatID != testGroup || !input.Preview.Disabled {
			t.Errorf("unexpected edit: %+v, %v", input, err)
		}
		edits = append(edits, input)
		if respond != nil {
			return respond(input)
		}
		return botOK(message{ID: input.ID, Chat: chat{ID: input.ChatID}})
	})
	return &edits
}

func TestTelegramPlanReplayEditsOneCardPerRoleUntilTurnEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := conversation.PlanItem{Text: "inspect @owner", Status: conversation.PlanInProgress}
		completed := conversation.PlanItem{Text: "inspect @owner", Status: conversation.PlanCompleted}
		peer := conversation.PlanItem{Text: "review", Status: conversation.PlanPending}
		bsonUpdate := planEvent(6, conversation.Primary, "turn")
		bsonUpdate.Data["items"] = bson.A{bson.D{{Key: "text", Value: completed.Text}, {Key: "status", Value: completed.Status}}}
		invalid := planEvent(7, conversation.Primary, "turn")
		delete(invalid.Data, "items")
		claude := planEvent(11, conversation.Primary, "turn", first)
		claude.Agent = "claude"
		f := setupChatFixture(t,
			planTurnEvent(1, "turn", "started"),
			planEvent(2, conversation.Primary, "turn"),
			planEvent(3, conversation.Primary, "turn", first),
			planEvent(4, conversation.Primary, "turn", first),
			planEvent(5, conversation.Peer, "peer-turn", peer),
			bsonUpdate, invalid,
			planEvent(8, conversation.Primary, "turn"),
			planEvent(9, conversation.Primary, "turn", completed),
			planTurnEvent(10, "turn", "completed"),
			claude,
			planEvent(12, conversation.Primary, "turn", first),
			planTurnEvent(13, "next", "started"),
			planEvent(14, conversation.Primary, "next", first),
		)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
		})
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 14 || len(f.posted) != 4 || len(*edits) != 3 {
			t.Fatalf("checkpoint %d, posts %d, edits %d", f.links.seq.Load(), len(f.posted), len(*edits))
		}
		for i, expected := range [][]string{{"Primary", "Plan", "◐ inspect @\u200bowner"}, {"Peer", "Plan", "☐ review"}, {"Primary", "Done"}, {"Primary", "Plan"}} {
			for _, fragment := range expected {
				if !strings.Contains(f.posted[i].Text, fragment) {
					t.Errorf("post %d lacks %q", i, fragment)
				}
			}
		}
		for i, want := range []string{"☑ inspect", "Plan cleared", "☑ inspect"} {
			if edit := (*edits)[i]; edit.ID != 1 || !strings.Contains(edit.Text, want) {
				t.Errorf("edit %d = %+v, want ID 1 and %q", i, edit, want)
			}
		}
	})
}

func TestTelegramPlanResumesAnUnconfirmedEditOnTheSameMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		item := conversation.PlanItem{Text: "step", Status: conversation.PlanPending}
		done := item
		done.Status = conversation.PlanCompleted
		f := setupChatFixture(t, planEvent(1, conversation.Primary, "turn", item), planEvent(2, conversation.Primary, "turn", done))
		var attempts int
		edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
			attempts++
			switch attempts {
			case 1:
				return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 2}})
			case 2:
				return nil, errors.New("lost edit acknowledgement")
			default:
				return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": notModifiedDescription})
			}
		})
		w := f.worker
		w.checkLinkedChat(testGroup)
		r := w.room(testGroup)
		<-r.output.Reader.Done

		if f.links.seq.Load() != 2 || f.count("Plan\n\n", testGroup) != 1 || len(*edits) != 3 || (*edits)[2] != (*edits)[1] {
			t.Fatalf("retry replaced the plan card or changed the edit: seq %d, edits %+v", f.links.seq.Load(), *edits)
		}
	})
}

func TestTelegramPlanClosesOnlyTheUneditableTurn(t *testing.T) {
	for _, reason := range []string{editNotFoundDescription, "Bad Request: message can't be edited"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := conversation.PlanItem{Text: "step", Status: conversation.PlanPending}
				done := first
				done.Status = conversation.PlanCompleted
				f := setupChatFixture(t, planEvent(1, conversation.Primary, "turn", first), planEvent(2, conversation.Primary, "turn", done),
					planEvent(3, conversation.Primary, "turn", done), planTurnEvent(4, "next", "started"), planEvent(5, conversation.Primary, "next", first))
				refused := false
				edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
					if refused {
						return botOK(message{ID: edit.ID, Chat: chat{ID: edit.ChatID}})
					}
					refused = true
					return botRefusal(400, 400, reason)
				})
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if f.links.seq.Load() != 5 || f.count("Plan\n\n", testGroup) != 2 || len(*edits) != 1 || f.worker.room(testGroup).deliveryDelay.Load() != nil {
					t.Fatalf("uneditable card changed replay or was recreated: seq %d, edits %+v", f.links.seq.Load(), *edits)
				}
			})
		})
	}
}

func TestTelegramPlanOnlyRepeatsAnUnconfirmedCreate(t *testing.T) {
	for _, createAmbiguous := range []bool{false, true} {
		name := "checkpoint"
		if createAmbiguous {
			name = "create"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				item := conversation.PlanItem{Text: "step", Status: conversation.PlanPending}
				f := setupChatFixture(t, planEvent(1, conversation.Primary, "turn", item), planEvent(2, conversation.Primary, "turn", item))
				wantPosts, wantMarked := 1, 0
				if createAmbiguous {
					wantPosts, wantMarked = 2, 1
					f.reply = func(post sendMessage) (*http.Response, error) {
						if strings.Contains(post.Text, "Plan\n\n") && f.count("Plan\n\n", testGroup) == 1 {
							return nil, errors.New("lost create acknowledgement")
						}
						return nil, nil
					}
				} else {
					f.links.interruptAdvance = func(_ context.Context, seq uint64) error {
						if seq == 1 {
							f.links.seq.Store(seq)
							return errors.New("lost checkpoint acknowledgement")
						}
						return nil
					}
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if f.links.seq.Load() != 2 || f.count("Plan\n\n", testGroup) != wantPosts ||
					f.count(possibleDuplicatePrefix, testGroup) != wantMarked ||
					f.worker.room(testGroup).deliveryDelay.Load() != nil {
					t.Fatalf("ambiguous %s produced wrong checkpoint or duplicate Plan: seq %d", name, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramPlanAfterAnUnconfirmedMarkedCreateStartsNormally(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := conversation.PlanItem{Text: "original step", Status: conversation.PlanPending}
		second := conversation.PlanItem{Text: "following step", Status: conversation.PlanInProgress}
		f := setupChatFixture(t, planEvent(1, conversation.Primary, "turn", first), planEvent(2, conversation.Primary, "turn", second))
		f.reply = func(post sendMessage) (*http.Response, error) {
			if strings.Contains(post.Text, first.Text) {
				return nil, errors.New("lost plan acknowledgement")
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 2 || len(f.posted) != 3 ||
			!strings.HasPrefix(f.posted[1].Text, possibleDuplicatePrefix) ||
			strings.HasPrefix(f.posted[2].Text, possibleDuplicatePrefix) || !strings.Contains(f.posted[2].Text, second.Text) {
			t.Fatalf("new plan inherited the prior event's marker: cursor=%d posts=%+v", f.links.seq.Load(), f.posted)
		}
	})
}

func TestTelegramPlanHistoryGapAndLinkGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		item := conversation.PlanItem{Text: "step", Status: conversation.PlanPending}
		f := setupChatFixture(t)
		old := testOutputSink(f)
		ctx, current := f.worker.ctx, f.source.current
		if result := old.SendEvent(ctx, current, planEvent(1, conversation.Primary, "original", item)); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		next := planEvent(5, conversation.Primary, "after-gap", item)
		if result := old.SendEvent(ctx, current, next); result.Outcome != delivery.Ignored {
			t.Fatalf("accepted another turn without a start or gap: %v", result)
		}
		if result := old.SendGap(ctx, current, delivery.Gap{From: 2, Through: 4}); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		if result := old.SendEvent(ctx, current, next); result.Outcome != delivery.Delivered {
			t.Fatalf("gap did not permit the next turn: %v", result)
		}
		generation := "new-link"
		f.links.generation.Store(&generation)
		fresh := testOutputSink(f)
		if result := fresh.SendEvent(ctx, current, next); result.Outcome != delivery.Delivered {
			t.Fatalf("replacement link reused old Plan state: %v", result)
		}
		if f.count("Plan\n\n", testGroup) != 3 {
			t.Fatalf("unexpected cards: %+v", f.posted)
		}
	})
}

func TestTelegramPlanRenderFitsWholeStepsInTransportBudget(t *testing.T) {
	items := []conversation.PlanItem{
		{Text: "  inspect\n @owner  ", Status: conversation.PlanCompleted},
		{Text: strings.Repeat("🛠", 2300), Status: conversation.PlanInProgress},
		{Text: "final hidden step", Status: conversation.PlanPending},
	}
	got := renderPlan("Primary", items).plain
	if !utf8.ValidString(got) || textWidth(got) > textLimit || got != "Primary\n\nPlan\n\n☑ inspect @\u200bowner\n… 2 steps hidden" {
		t.Fatalf("invalid bounded plan text, width=%d", textWidth(got))
	}
	if got := renderPlan("", items[1:2]).plain; got != "Plan\n\n… 1 step hidden" {
		t.Fatalf("single oversized step: %q", got)
	}
}

func TestTelegramPlanEditUnavailabilityRequiresAnExactProviderResponse(t *testing.T) {
	for _, tc := range []struct {
		method, description string
		code                int
		unavailable         bool
	}{
		{"editMessageText", "Bad Request: message to edit not found", 400, true},
		{"editMessageText", "Bad Request: message can't be edited", 400, true},
		{"editMessageText", "Bad Request: message to edit not found: private text", 400, false},
		{"editMessageText", "Bad Request: unrelated refusal", 400, false},
		{"editMessageText", "Bad Request: message to edit not found", 403, false},
		{"sendMessage", "Bad Request: message to edit not found", 400, false},
	} {
		client := newClient(botToken)
		client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return botResponse(tc.code, map[string]any{"ok": false, "error_code": tc.code, "description": tc.description})
		})
		var result message
		err := client.call(t.Context(), tc.method, struct{}{}, &result)
		var refusal apiRefusal
		if !errors.As(err, &refusal) || refusal.code != tc.code || errors.Is(err, errMessageEditUnavailable) != tc.unavailable {
			t.Errorf("unexpected classification for %s %d %q: %v", tc.method, tc.code, tc.description, err)
		}
		if err != nil && strings.Contains(err.Error(), "private text") {
			t.Error("provider description leaked")
		}
	}
}
