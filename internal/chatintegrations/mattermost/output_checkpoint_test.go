package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type interruptedOutputCheckpoint struct {
	replayLinkStore
	entered     chan *OutputThreads
	interrupted atomic.Bool
}

func (s *interruptedOutputCheckpoint) AdvanceMattermostCheckpoint(ctx context.Context, link Link, previous delivery.Checkpoint, seq uint64, threads *OutputThreads) (bool, error) {
	if seq != 1 || !s.interrupted.CompareAndSwap(false, true) {
		return s.replayLinkStore.AdvanceMattermostCheckpoint(ctx, link, previous, seq, threads)
	}
	s.entered <- threads
	<-ctx.Done()
	return false, ctx.Err()
}

func TestMattermostAcknowledgedOutputSurvivesInterruptedCheckpoint(t *testing.T) {
	for _, path := range []struct {
		name    string
		refusal bool
		tool    bool
	}{
		{name: "last part"},
		{name: "permanent refusal notice", refusal: true},
		{name: "tool and working anchor", tool: true},
	} {
		t.Run(path.name+"/CAS not applied", func(t *testing.T) {
			checkAcknowledgedMattermostOutput(t, path.refusal, path.tool, false)
		})
		t.Run(path.name+"/CAS applied", func(t *testing.T) {
			checkAcknowledgedMattermostOutput(t, path.refusal, path.tool, true)
		})
	}
}

func checkAcknowledgedMattermostOutput(t *testing.T, refusal, tool, committed bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const server = "https://mattermost.invalid"
		source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
			ID: "room", Status: conversation.StatusStopped,
		}}
		limit := "2"
		if tool {
			start := threadTool(conversation.Primary, "tool", "started")
			start.Seq = 1
			source.events = append(source.events, start)
			next := threadTool(conversation.Primary, "next-tool", "started")
			next.Seq = 2
			source.events = append(source.events, next)
			source.current.EventSeq = 2
			limit = "16383"
		} else {
			source.publish(1, "abcd")
			source.publish(2, "ef")
		}
		link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
		initial := delivery.Checkpoint{Generation: "generation", Seeded: true}
		store := &interruptedOutputCheckpoint{entered: make(chan *OutputThreads, 1),
			replayLinkStore: replayLinkStore{link: link, cursor: initial}}
		w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
		var sent []string
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			reply := func(value any) (*http.Response, error) {
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
			}
			switch req.URL.Path {
			case "/api/v4/channels/channel":
				return reply(channel{ID: "channel", Type: "P"})
			case "/api/v4/channels/channel/posts":
				return reply(receiptPage())
			case "/api/v4/channels/channel/members/new-owner", "/api/v4/channels/channel/members/new-bot", "/api/v4/posts/controls/patch":
				return reply(nil)
			case "/api/v4/users/new-bot/channels":
				return reply([]channel{{ID: "channel", Type: "P"}})
			case "/api/v4/config/client":
				return reply(map[string]string{"MaxPostSize": limit})
			case "/api/v4/posts":
				var p post
				if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
					return nil, err
				}
				if p.PendingPostID != "" {
					if refusal && (p.Message == "cd" || p.Message == "c") {
						return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody}, nil
					}
					message := p.Message
					if tool && p.Props["attachments"] != nil {
						message = decodeBudgetTestCard(t, p).Title
						if p.RootID != "working-root" {
							t.Errorf("tool posted outside the acknowledged anchor: %+v", p)
						}
					}
					if strings.HasPrefix(message, "Pandbox could not deliver conversation event 1 in full.") {
						message = "refusal notice"
					}
					sent = append(sent, message)
				}
				p.ID = "controls"
				if p.Message == "Working…" {
					p.ID = "working-root"
				}
				return reply(p)
			default:
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
		})
		r := w.room(link.ChannelID)
		if err := w.resumeReader(t.Context(), r, link); err != nil {
			t.Fatal(err)
		}
		defer r.output.Stop()
		threads := inboundReceive(t, store.entered)
		want := []string{"ab", "cd"}
		if refusal {
			want[1] = "refusal notice"
		}
		if tool {
			want = []string{"Working…", "🔧 Read"}
		}
		if !slices.Equal(sent, want) {
			t.Fatalf("checkpoint was attempted before acknowledgement: writes=%q want=%q", sent, want)
		}
		r.output.Stop()
		if committed {
			// The database can finish applying an in-flight write after
			// its caller was cancelled.
			if applied, err := store.replayLinkStore.AdvanceMattermostCheckpoint(t.Context(), link, initial, 1, threads); err != nil || !applied {
				t.Fatalf("apply the interrupted checkpoint: %t %v", applied, err)
			}
		}
		if err := w.resumeReader(t.Context(), r, link); err != nil {
			t.Fatal(err)
		}
		<-r.output.Reader.Done
		if tool {
			want = append(want, "🔧 Read")
		} else {
			want = append(want, "ef")
		}
		checkpoint, err := store.MattermostCheckpoint(t.Context(), link)
		if err != nil || checkpoint.Seq != 2 || w.outputPaused(link) || !slices.Equal(sent, want) {
			t.Fatalf("writes=%q want=%q checkpoint=%+v pause=%t err=%v", sent, want, checkpoint, w.outputPaused(link), err)
		}
	})
}
