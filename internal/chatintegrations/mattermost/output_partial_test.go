package mattermost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestMattermostWorkingAnchorSharesTheToolDeliveryOutcome(t *testing.T) {
	for _, mode := range []string{"refused", "lost ACK", "too large"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkWorkingAnchorDelivery(t, mode) })
		})
	}
}

func checkWorkingAnchorDelivery(t *testing.T, mode string) {
	t.Helper()
	const server = "https://mattermost.invalid"
	start := threadTool(conversation.Primary, "tool", "started")
	start.Seq = 1
	source := &restartConversations{
		wake: make(chan struct{}), events: []conversation.Event{start},
		current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped},
	}
	source.publish(2, "Next agent text")
	link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
	store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
	var sent []post
	var resumed atomic.Bool
	refusalNotice := false
	var clockLostPost post
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(value any) (*http.Response, error) {
			body, err := json.Marshal(value)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
		}
		switch req.URL.Path {
		case "/api/v4/channels/channel":
			return reply(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/new-owner", "/api/v4/channels/channel/members/new-bot", "/api/v4/posts/controls/patch":
			return reply(nil)
		case "/api/v4/channels/channel/posts":
			if resumed.Load() && clockLostPost.ID != "" {
				return reply(receiptPage(clockLostPost))
			}
			return reply(receiptPage())
		case "/api/v4/channels/direct":
			return reply(channel{ID: "direct", Type: "D"})
		case "/api/v4/config/client":
			return reply(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/posts":
			var p post
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				return nil, err
			}
			p.ID = "controls"
			if p.ChannelID == "direct" {
				return reply(p)
			}
			if p.PendingPostID != "" {
				sent = append(sent, p)
				p.ID = fmt.Sprintf("accepted-%d", len(sent))
				if p.RootID != "" && !resumed.Load() {
					status := http.StatusForbidden
					switch mode {
					case "lost ACK":
						p.UserID = "new-bot"
						clockLostPost = p
						status = http.StatusBadGateway
					case "too large":
						status = http.StatusRequestEntityTooLarge
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				}
				if strings.Contains(p.Message, "could not deliver conversation event 1 in full") {
					checkpoint, err := store.MattermostCheckpoint(t.Context(), link)
					if err != nil || checkpoint.Seq != 0 {
						t.Errorf("checkpoint advanced before the refusal notice: %+v, %v", checkpoint, err)
					}
					refusalNotice = true
				}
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
	if mode == "too large" {
		<-r.output.Reader.Done
	} else {
		synctest.Wait()
	}
	checkpoint, _ := store.MattermostCheckpoint(t.Context(), link)
	if len(sent) < 2 || sent[0].Message != "Working…" || sent[0].RootID != "" || sent[1].RootID != "accepted-1" ||
		sent[0].PendingPostID == sent[1].PendingPostID {
		t.Fatalf("working anchor and tool attempts: %+v", sent)
	}
	if mode == "too large" {
		if !refusalNotice || checkpoint.Seq != 2 || len(sent) != 4 || sent[3].Message != "Next agent text" {
			t.Fatalf("a definite content refusal did not continue after its notice: writes=%+v checkpoint=%+v", sent, checkpoint)
		}
		return
	}
	if checkpoint.Seq != 0 || len(sent) != 2 || refusalNotice {
		t.Fatalf("partially delivered tool advanced: writes=%+v checkpoint=%+v", sent, checkpoint)
	}
	resumed.Store(true)
	if mode == "lost ACK" {
		time.Sleep(3 * time.Second)
	} else {
		w.enqueuePost(post{ID: "wake", ChannelID: r.id, UserID: "foreign"})
	}
	<-r.output.Reader.Done
	wantCount := 4 // anchor, declined tool attempt, successful retry, next reply
	if mode == "lost ACK" {
		wantCount = 3 // marker confirmed the earlier tool write
	}
	if checkpoint, _ = store.MattermostCheckpoint(t.Context(), link); checkpoint.Seq != 2 ||
		w.outputPaused(link) || len(sent) != wantCount || sent[wantCount-1].Message != "Next agent text" {
		t.Fatalf("recovery did not settle the tool in order: writes=%+v checkpoint=%+v", sent, checkpoint)
	}
	if mode == "refused" && (sent[2].PendingPostID != sent[1].PendingPostID || sent[2].RootID != sent[1].RootID) {
		t.Fatalf("tool retry changed its post identity: %+v", sent)
	}
}
