package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramRepliesUseConfirmedAuthorAndNeverQuotedText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		sink := testOutputSink(f)
		peer := agentText(1, "peer's reply")
		peer.Role = conversation.Peer
		for _, event := range []conversation.Event{peer, agentText(2, "primary's reply")} {
			if result := sink.SendEvent(w.ctx, f.source.current, event); result.Outcome != delivery.Delivered {
				t.Fatal(result)
			}
		}
		for id, role := range []conversation.Role{conversation.Peer, conversation.Primary} {
			m := telegramCommand(int64(100+id), time.Now(), "inspect this")
			// The provider's reply ID is the only evidence. Quoted text and
			// from fields can be unrelated to the actual author.
			if err := json.Unmarshal([]byte(`{"message_id":`+idString(int64(id+1))+`,"text":"Primary"}`), &m.ReplyTo); err != nil {
				t.Fatal(err)
			}
			<-dispatchRoomCommand(w, m)
			if len(f.source.inputs) != id+1 || f.source.inputs[id].To != role {
				t.Fatalf("reply to message %d routed to the wrong role: %+v", id+1, f.source.inputs)
			}
		}
	})
}

func TestTelegramReplyRoutingRefusesUnverifiablePosts(t *testing.T) {
	for _, scenario := range []string{"evicted", "new worker", "old generation", "lost publication acknowledgement", "neutral"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				r := w.room(testGroup)
				sink := testOutputSink(f)
				if scenario == "lost publication acknowledgement" {
					f.reply = func(sendMessage) (*http.Response, error) { return nil, errors.New("lost acknowledgement") }
				}
				if scenario == "neutral" {
					w.say(w.ctx, r, "Room status")
				} else if result := sink.SendEvent(w.ctx, f.source.current, agentText(1, "agent post")); scenario == "lost publication acknowledgement" && result.Outcome != delivery.Unconfirmed {
					t.Fatalf("test did not lose the acknowledgement: %+v", result)
				}
				f.reply = nil
				switch scenario {
				case "evicted":
					for id := 2; id <= agentReplyHistory+1; id++ {
						sink.rememberAgentPost(int64(id), conversation.Peer)
					}
					if len(w.posts.entries) != agentReplyHistory {
						t.Fatal("reply history exceeded its bound")
					}
				case "new worker":
					w.posts = agentReplyPosts{}
				case "old generation":
					newGeneration := "relinked"
					f.links.generation.Store(&newGeneration)
				}
				m := telegramCommand(800, time.Now(), "/peer inspect this")
				m.ReplyTo = &repliedMessage{ID: 1}
				<-dispatchRoomCommand(w, m)
				if len(f.source.inputs) != 0 || f.count(unverifiedReply, testGroup) != 1 {
					t.Fatalf("unknown author was routed or lacked the hint: %+v, %+v", f.source.inputs, f.posted)
				}
			})
		})
	}
}

func TestTelegramPeerInputRequiresPairAndOwnBot(t *testing.T) {
	for _, paired := range []bool{false, true} {
		t.Run(map[bool]string{false: "solo", true: "pair"}[paired], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				w.config.Username = "pandbox_bot"
				if paired {
					f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{Role: conversation.Peer})
				}
				at := time.Now()
				for i, text := range []string{"/peer First", "/peer@Pandbox_BOT Second", "/peer@other_bot third", "peer review this", "plain"} {
					<-dispatchRoomCommand(w, telegramCommand(int64(i+1), at, text))
				}
				want := []conversation.SendRequest{
					{To: conversation.Primary, Text: "peer review this"},
					{To: conversation.Primary, Text: "plain"},
				}
				if !paired {
					if f.count("This is a solo room.", testGroup) != 2 {
						t.Fatalf("solo peer command was not refused: %+v", f.source.inputs)
					}
				} else {
					want = append([]conversation.SendRequest{
						{To: conversation.Peer, Text: "First"},
						{To: conversation.Peer, Text: "Second"},
					}, want...)
				}
				if len(f.source.inputs) != len(want) {
					t.Fatalf("unexpected input: %+v", f.source.inputs)
				}
				for i, expected := range want {
					if req := f.source.inputs[i]; req.To != expected.To || req.Text != expected.Text {
						t.Errorf("input %d = %+v", i, req)
					}
				}
			})
		})
	}
}

func TestTelegramAlbumReplyRoutesCaptionAndFilesToConfirmedPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, uploads := attachmentFixture(t)
		w := f.worker
		sink := testOutputSink(f)
		peer := agentText(1, "attach both logs")
		peer.Role = conversation.Peer
		if result := sink.SendEvent(w.ctx, f.source.current, peer); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		first := attachmentUpdate(12, "album-reply")
		second := attachmentUpdate(13, "album-reply")
		second.Message.Caption = "the requested logs"
		second.Message.ReplyTo = &repliedMessage{ID: 1}
		w.handle(first)
		w.handle(second)
		time.Sleep(albumMaxWindow)
		synctest.Wait()
		if len(f.source.inputs) != 1 || len(*uploads) != 2 || f.source.inputs[0].To != conversation.Peer ||
			f.source.inputs[0].Text != "the requested logs" || !strings.HasSuffix(f.source.inputs[0].IdempotencyKey, ":album:album-reply") {
			t.Fatalf("album lost its verified target or caption: %+v", f.source.inputs)
		}
	})
}

func TestTelegramReplyRetryKeepsRoleAndChecksGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		s := &replacingInputSource{outputSource: f.source, replace: func() {
			generation := "replacement"
			f.links.generation.Store(&generation)
		}}
		w.service.deps.Conversations = s
		sink := testOutputSink(f)
		sink.rememberAgentPost(6, conversation.Peer)
		m := telegramCommand(7, time.Now(), "inspect")
		m.ReplyTo = &repliedMessage{ID: 6}
		<-dispatchRoomCommand(w, m)
		if len(f.source.inputs) != 1 || f.source.inputs[0].To != conversation.Peer {
			t.Fatalf("replayed reply crossed generations or changed role: %+v", f.source.inputs)
		}
	})
}

type replacingInputSource struct {
	*outputSource
	replace func()
}

func (s *replacingInputSource) SendMessage(ctx context.Context, input conversation.SendRequest) (conversation.Message, error) {
	_, _ = s.outputSource.SendMessage(ctx, input)
	s.replace()
	return conversation.Message{}, conversation.ErrUnconfirmed
}
