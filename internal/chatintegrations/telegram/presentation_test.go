package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestTelegramThinkingDetailsOffKeepsOnePostPerRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := []conversation.Event{
			thinkingEvent(1, "private first block"),
			thinkingEvent(2, strings.Repeat("private 🛠 block ", textLimit)),
			{Seq: 3, Type: conversation.EventAgentContext},
			thinkingEvent(4, "private third block"),
			agentText(5, "answer"),
			thinkingEvent(6, "new run"),
			thinkingEvent(7, "one more"),
		}
		f := setupChatFixture(t, events...)
		f.worker.presentation.Store(&installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorBot})
		edits := trackPresentationEdits(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 7 || len(*edits) != 0 || len(f.posted) != 3 {
			t.Fatalf("checkpoint=%d edits=%d posts=%d", f.links.seq.Load(), len(*edits), len(f.posted))
		}
		thinking := []agentTextEntity{{Type: "bold", Length: textWidth("Thinking")}}
		for i, want := range []string{"Thinking", "answer", "Thinking"} {
			entities := thinking
			if want == "answer" {
				entities = nil
			}
			if p := f.posted[i]; p.Text != want || !slices.Equal(p.Entities, entities) {
				t.Fatalf("post %d = %+v", i, p)
			}
		}
	})
}

func TestTelegramAuthorLineAndThinkingKeepTheirOriginalPresentationOnEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		edits := trackPresentationEdits(t, f)
		current := f.source.current
		current.Participants[0].Spec = conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}
		sink := testOutputSink(f)
		send := func(event conversation.Event) {
			event.Agent = "claude"
			if got := sink.SendEvent(t.Context(), current, event); got.Outcome != delivery.Delivered {
				t.Fatalf("event %d: %+v", event.Seq, got)
			}
		}
		send(agentText(1, "answer"))
		current.Participants = append(current.Participants, conversation.Participant{Role: conversation.Peer})
		send(thinkingEvent(2, "visible first block"))
		f.worker.presentation.Store(&installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorBot})
		send(thinkingEvent(3, "visible second block"))
		send(agentText(4, "plain answer"))
		send(thinkingEvent(5, "hidden first block"))
		const solo = "Claude Code · Opus 5.5"
		const pair = "Primary · Claude Code · Opus 5.5"
		for i, want := range []struct{ label, body string }{
			{solo, "answer"}, {pair, "Thinking\n\nvisible first block"}, {"", "plain answer"}, {"", "Thinking"},
		} {
			line := authorLine(want.label)
			entities := line.entities()
			if strings.HasPrefix(want.body, "Thinking") {
				entities = append(entities, agentTextEntity{Type: "bold", Offset: textWidth(line.prefix()), Length: textWidth("Thinking")})
			}
			if p := f.posted[i]; p.Text != line.prefix()+want.body || !slices.Equal(p.Entities, entities) {
				t.Fatalf("post %d = %+v", i, p)
			}
		}
		if len(*edits) != 1 {
			t.Fatalf("unexpected edits: %+v", *edits)
		}
		edit := (*edits)[0]
		if edit.MessageID != 2 || edit.Text != pair+"\n\nThinking\n\nvisible first block\n\nvisible second block" ||
			!slices.Equal(edit.Entities, []agentTextEntity{{Type: "bold", Length: textWidth(pair)}, {Type: "bold", Offset: textWidth(pair + "\n\n"), Length: textWidth("Thinking")}}) {
			t.Fatalf("edit changed original presentation: %+v", edit)
		}
	})
}

type presentationEdit struct {
	MessageID int64             `json:"message_id"`
	Text      string            `json:"text"`
	Entities  []agentTextEntity `json:"entities"`
}

func trackPresentationEdits(t *testing.T, f *chatFixture) *[]presentationEdit {
	t.Helper()
	var edits []presentationEdit
	f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/editMessageText") {
			return f.request(req)
		}
		var edit presentationEdit
		if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
			t.Fatal(err)
		}
		edits = append(edits, edit)
		return botOK(message{ID: edit.MessageID, Chat: chat{ID: testGroup}})
	})
	return &edits
}

func TestTelegramMessageFilterFinishesVisibleToolAndAdvancesCheckpoint(t *testing.T) {
	for _, filter := range []bool{false, true} {
		name := "all visible"
		if filter {
			name = "mid-turn hide Peer and Tool calls"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, done := toolEvent(2, "started"), toolEvent(4, "completed")
				done.Data["is_error"] = true
				hiddenStart, hiddenDone := toolEvent(5, "started"), toolEvent(6, "completed")
				hiddenStart.Data["tool_id"], hiddenDone.Data["tool_id"] = "hidden", "hidden"
				hiddenStart.Data["name"], hiddenDone.Data["name"] = "hidden tool name", "hidden tool name"
				peer, peerAgain := agentText(8, "The peer checked the result."), agentText(10, "The peer confirmed the result.")
				peer.Role, peerAgain.Role = conversation.Peer, conversation.Peer
				thinking := thinkingEvent(7, "Checking the details.")
				thinking.Role = conversation.Peer
				f := setupChatFixture(t, agentText(1, "Build started."), start, agentText(3, "Filtering starts here."), done, hiddenStart, hiddenDone,
					thinking, peer, agentText(9, "Back to all messages."), peerAgain)
				setFeedPair(f)
				f.reply = func(post sendMessage) (*http.Response, error) {
					if filter && strings.HasSuffix(post.Text, "Filtering starts here.") {
						f.worker.presentation.Store(&installation.ChatPresentation{ThinkingDetails: true, DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools})
					}
					if strings.HasSuffix(post.Text, "Back to all messages.") {
						if got := f.links.seq.Load(); got != 8 {
							t.Errorf("filter did not advance through hidden events: %d", got)
						}
						f.worker.presentation.Store(&installation.ChatPresentation{ThinkingDetails: true})
					}
					return nil, nil
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if got := f.links.seq.Load(); got != 10 {
					t.Fatalf("checkpoint=%d", got)
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				for _, p := range f.posted {
					t.Logf("Post %q", p.Text)
				}
				for _, p := range f.edits {
					t.Logf("Edit %q", p.Text)
				}
				for _, visible := range []string{"Build started.", "Filtering starts here.", "Back to all messages.", "The peer confirmed the result."} {
					if f.count(visible, testGroup) != 1 {
						t.Fatalf("%q was lost or replayed", visible)
					}
				}
				for _, content := range []string{"The peer checked the result.", "Thinking"} {
					if (f.count(content, testGroup) != 0) == filter {
						t.Fatalf("wrong visibility for %q", content)
					}
				}
				var visibleFinished bool
				for _, edit := range f.edits {
					visibleFinished = visibleFinished || edit.MessageID == 2 && !strings.Contains(edit.Text, "Running shell")
				}
				hiddenTool := f.count("hidden tool name", testGroup) != 0
				if !visibleFinished || hiddenTool == filter || filter && f.count("Tool failed", testGroup) != 0 {
					t.Fatalf("unexpected tool presentation: existing card finished=%v, hidden tool visible=%v", visibleFinished, hiddenTool)
				}
			})
		})
	}
}

func TestTelegramSplitPeerOutputSettlesBeforeReadingNewFilter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := "known first part " + strings.Repeat("a", activityBodyWidth-100) + "\n\nunconfirmed part " + strings.Repeat("b", 250)
		split, nextPeer := agentText(1, text), agentText(2, "now hidden")
		split.Role, nextPeer.Role = conversation.Peer, conversation.Peer
		f := setupChatFixture(t, split, nextPeer, agentText(3, "still on"))
		setFeedPair(f)
		writes, attempts := 0, 0
		f.reply = func(post sendMessage) (*http.Response, error) {
			switch {
			case strings.Contains(post.Text, "known first part"):
				writes++
			case strings.Contains(post.Text, "unconfirmed part"):
				attempts++
				f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer})
				if (attempts == 2) != strings.HasPrefix(post.Text, possibleDuplicatePrefix) {
					t.Errorf("unexpected marking for attempt %d", attempts)
				}
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if writes != 1 || attempts != 2 || f.links.seq.Load() != 3 || f.count("now hidden", testGroup) != 0 || f.count("still on", testGroup) != 1 {
			t.Fatalf("first part=%d, second part attempts=%d, checkpoint=%d", writes, attempts, f.links.seq.Load())
		}
	})
}

func TestTelegramSuccessfulDeliveryWithoutCardSettlesInputAndContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivered := conversation.Event{Seq: 1, Type: conversation.EventMessageDelivered,
			Data: map[string]any{"message_id": "input"}}
		f := setupChatFixture(t, delivered, agentText(2, "Primary proceeds"))
		f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer})
		calls := 0
		f.source.readMessage = func(context.Context, string, string, string) (conversation.Message, error) {
			calls++
			return conversation.Message{}, errors.New("original lookup unavailable")
		}
		sink := testOutputSink(f)
		sink.marks.register("input", 99)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		start := delivery.Checkpoint{Generation: sink.generation, Seeded: true}
		err := testReader(f, sink).Run(ctx, start)
		if err != nil || calls != 0 || len(sink.marks.pending) != 0 || sink.marks.messageID("input") != 99 ||
			f.links.seq.Load() != 2 || f.count("Primary proceeds", testGroup) != 1 {
			t.Fatalf("cursor=%d lookup calls=%d pending=%v posts=%+v err=%v", f.links.seq.Load(), calls, sink.marks.pending, f.posted, err)
		}
	})
}

func TestTelegramVisiblePartnerPostSettlesAfterFiltering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		setFeedPair(f)
		sink := testOutputSink(f)
		sent := partnerEvent(1, conversation.Primary, "shared", "Keep the original body.")
		if got := sink.SendEvent(t.Context(), f.source.current, sent); got.Outcome != delivery.Delivered {
			t.Fatal(got)
		}
		f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessageBetweenAgents})
		outcome := partnerOutcome(2, conversation.EventMessageDropped, conversation.Peer, "shared", "hidden_reason")
		if got := sink.SendEvent(t.Context(), f.source.current, outcome); got.Outcome != delivery.Delivered {
			t.Fatalf("visible submission did not settle: %+v", got)
		}
		if len(f.posted) != 1 || len(f.edits) != 1 || !strings.Contains(f.edits[0].Text, "not delivered") ||
			!strings.Contains(f.edits[0].Text, "Keep the original body.") || strings.Contains(f.edits[0].Text, "hidden reason") {
			t.Fatalf("unexpected provider writes: posts=%+v edits=%+v", f.posted, f.edits)
		}
	})
}

func TestTelegramHiddenTurnWithDeletedActivitySkipsWithoutReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		setFeedPair(f)
		sink := testOutputSink(f)
		start := toolEvent(1, "started")
		start.Role = conversation.Peer
		if got := sink.SendEvent(t.Context(), f.source.current, start); got.Outcome != delivery.Delivered {
			t.Fatal(got)
		}
		f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer})
		f.editReply = func(string, editMessage) (*http.Response, error) {
			return botRefusal(400, 400, editNotFoundDescription)
		}
		turn := planTurnEvent(2, start.TurnID, "completed")
		turn.Role, turn.ExecutionID = start.Role, start.ExecutionID
		got := sink.SendEvent(t.Context(), f.source.current, turn)
		if got.Outcome != delivery.Skipped || len(f.posted) != 1 || len(f.edits) != 1 {
			t.Fatalf("gone card must be skipped without a replacement: result=%+v posts=%d edits=%d", got, len(f.posted), len(f.edits))
		}
	})
}
