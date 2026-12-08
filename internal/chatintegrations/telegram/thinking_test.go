package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/anchorplacement/placementtest"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramUsesSharedAnchorBoundaries(t *testing.T) {
	fixture := placementtest.LoadBoundaries[conversation.Event](t, "../../../testdata/anchor-boundaries.json")
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, fixture.Events...)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
		})
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if seq := f.links.seq.Load(); seq != uint64(len(fixture.Events)) {
			t.Fatalf("reader stopped at %d", seq)
		}
		messageFor := func(seq uint64) int64 {
			event := fixture.Events[seq-1]
			text, _ := event.Data["text"].(string)
			if event.Type == conversation.EventAgentTool {
				text = "Running " + event.Data["name"].(string)
			}
			for index, post := range f.posted {
				if strings.Contains(post.Text, text) {
					return int64(index + 1)
				}
			}
			for _, edit := range *edits {
				if strings.Contains(edit.Text, text) {
					return edit.ID
				}
			}
			return 0
		}
		for _, tool := range fixture.ToolAnchors {
			if got, want := messageFor(tool.Seq), messageFor(tool.AnchorSeq); got == 0 || got != want {
				t.Errorf("tool %d used message %d, want %d", tool.Seq, got, want)
			}
		}
		if root := messageFor(7); root == messageFor(1) || root == messageFor(5) {
			t.Fatal("replacement did not open its own Working root")
		}
	})
}

func TestTelegramThinkingSharedChains(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/thinking-chains.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name   string
			Events []conversation.Event
			Chains [][]uint64
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.Cases) == 0 {
		t.Fatalf("load Thinking chains: %v", err)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t, tc.Events...)
				f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
					Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
				})
				edits := trackCardEdits(t, f, nil)
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if got, want := f.links.seq.Load(), tc.Events[len(tc.Events)-1].Seq; got != want {
					t.Fatalf("checkpoint = %d, want %d", got, want)
				}
				checkThinkingChains(t, tc.Events, tc.Chains, f.posted, *edits)
			})
		})
	}
}

func checkThinkingChains(t *testing.T, events []conversation.Event, chains [][]uint64, posts []sendMessage, edits []cardEditRequest) {
	t.Helper()
	bySeq := make(map[uint64]conversation.Event, len(events))
	for _, event := range events {
		bySeq[event.Seq] = event
	}
	var wantEdits []cardEditRequest
	root := 0
	for i, post := range posts {
		prefix, block, isThinking := strings.Cut(post.Text, "\n\nThinking\n\n")
		if !isThinking {
			continue
		}
		if root >= len(chains) {
			t.Fatalf("unexpected Thinking root: %q", post.Text)
		}
		chain := chains[root]
		first := bySeq[chain[0]]
		if block != first.Data["text"] || !strings.HasPrefix(prefix, roleName(first.Role)+" · ") {
			t.Fatalf("root %d does not show event %d: %q", root, first.Seq, post.Text)
		}
		text := post.Text
		for _, seq := range chain[1:] {
			text += "\n\n" + bySeq[seq].Data["text"].(string)
			wantEdits = append(wantEdits, cardEditRequest{ChatID: testGroup, ID: int64(i + 1), Text: text, Preview: linkPreview{Disabled: true}})
		}
		root++
	}
	if root != len(chains) || !slices.Equal(edits, wantEdits) {
		t.Fatalf("Thinking roots = %d, want %d; edits = %+v, want %+v", root, len(chains), edits, wantEdits)
	}
}

func thinkingEvent(seq uint64, text string) conversation.Event {
	return conversation.Event{ConversationID: "conversation", Seq: seq, Type: conversation.EventAgentReasoning,
		Role: conversation.Primary, Agent: "codex", TurnID: "turn", Generation: 1, ExecutionID: "execution",
		Full: true, Data: map[string]any{"text": text, "item_id": "fixture"}}
}

func TestTelegramThinkingRollsOverAtTheCardBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := thinkingEvent(1, strings.Repeat("🛠", 1800))
		f := setupChatFixture(t, first, thinkingEvent(2, ""), thinkingEvent(3, "continuation"), thinkingEvent(4, "more"))
		width := textWidth(f.worker.outputAuthorLine(f.source.current, first).prefix() + "Thinking\n\n" + first.Data["text"].(string) + "\n\n")
		second := strings.Repeat("界", (thinkingTextLimit-activityFooterWidth)-width)
		f.source.events[1].Data["text"] = second
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 4 || len(f.posted) != 2 || len(*edits) != 2 {
			t.Fatalf("rollover: seq=%d, posts=%d, edits=%d", f.links.seq.Load(), len(f.posted), len(*edits))
		}
		firstEdit, secondEdit := (*edits)[0], (*edits)[1]
		if firstEdit.ID != 1 || textWidth(firstEdit.Text) != (thinkingTextLimit-activityFooterWidth) ||
			firstEdit.Text != f.posted[0].Text+"\n\n"+second || !strings.HasSuffix(f.posted[1].Text, "\n\ncontinuation") ||
			secondEdit.ID != 2 || secondEdit.Text != f.posted[1].Text+"\n\nmore" {
			t.Fatal("overflow removed visible text or appended to the wrong card")
		}
	})
}

func TestTelegramThinkingRetriesTheSameEditAfterLostAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, thinkingEvent(1, "first"), thinkingEvent(2, "second"))
		attempts := 0
		edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
			attempts++
			if edit.ID != 1 || f.links.seq.Load() != 1 {
				t.Fatalf("wrong edit target or early checkpoint: id=%d, seq=%d", edit.ID, f.links.seq.Load())
			}
			if attempts == 1 {
				return nil, context.DeadlineExceeded
			}
			return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": notModifiedDescription})
		})
		w := f.worker
		w.checkLinkedChat(testGroup)
		r := w.room(testGroup)
		<-r.output.Reader.Done
		if f.links.seq.Load() != 2 || f.count("\n\nThinking\n\n", testGroup) != 1 ||
			len(*edits) != 2 || (*edits)[0] != (*edits)[1] {
			t.Fatalf("retry changed the edit: seq=%d, edits=%+v", f.links.seq.Load(), *edits)
		}
	})
}

func TestTelegramThinkingReplacesADeletedAnchor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, thinkingEvent(1, "first"), thinkingEvent(2, "second"), thinkingEvent(3, "third"))
		edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
			if edit.ID == 1 {
				return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
			}
			return botOK(message{ID: edit.ID, Chat: chat{ID: edit.ChatID}})
		})
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 3 || len(f.posted) != 2 || len(*edits) != 2 ||
			(*edits)[0].ID != 1 || (*edits)[1].ID != 2 || !strings.HasSuffix(f.posted[1].Text, "\n\nsecond") ||
			(*edits)[1].Text != f.posted[1].Text+"\n\nthird" {
			t.Fatalf("deleted anchor was not replaced: seq=%d, posts=%d, edits=%+v", f.links.seq.Load(), len(f.posted), *edits)
		}
	})
}

func TestTelegramThinkingDoesNotReuseAnchorAfterRelink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		edits := trackCardEdits(t, f, nil)
		old := testOutputSink(f)
		ctx, current := f.worker.ctx, f.source.current
		if result := old.SendEvent(ctx, current, thinkingEvent(1, "old link")); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		generation := "replacement"
		f.links.generation.Store(&generation)
		fresh := testOutputSink(f)
		if result := fresh.SendEvent(ctx, current, thinkingEvent(2, "new link")); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		if len(*edits) != 0 || len(f.posted) != 2 || !strings.HasSuffix(f.posted[1].Text, "\n\nnew link") {
			t.Fatalf("replacement link reused the old card: posts=%d, edits=%+v", len(f.posted), *edits)
		}
	})
}

func TestTelegramThinkingStartsANewCardAfterARetentionGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, thinkingEvent(1, "before the gap"), thinkingEvent(3, "after the gap"))
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 3 || len(*edits) != 0 ||
			f.count("\n\nThinking\n\n", testGroup) != 2 || f.count("retained history no longer includes", testGroup) != 1 {
			t.Fatalf("retention gap did not split Thinking: seq=%d, posts=%+v, edits=%+v", f.links.seq.Load(), f.posted, *edits)
		}
	})
}
