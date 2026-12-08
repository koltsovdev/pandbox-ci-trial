package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type delayedRoomCheckpoint struct {
	replayLinkStore
	readCount    atomic.Int32
	holdNextRead atomic.Bool
	casEntered   chan struct{}
	allowCAS     chan struct{}
	readCaptured chan delivery.Checkpoint
	returnRead   chan struct{}
}

func (s *delayedRoomCheckpoint) MattermostCheckpoint(ctx context.Context, link Link) (OutputCheckpoint, error) {
	checkpoint, err := s.replayLinkStore.MattermostCheckpoint(ctx, link)
	s.readCount.Add(1)
	if err == nil && s.holdNextRead.CompareAndSwap(true, false) {
		s.readCaptured <- checkpoint.Checkpoint
		select {
		case <-s.returnRead:
		case <-ctx.Done():
			return OutputCheckpoint{}, ctx.Err()
		}
	}
	return checkpoint, err
}

func (s *delayedRoomCheckpoint) AdvanceMattermostCheckpoint(ctx context.Context, link Link, previous delivery.Checkpoint, seq uint64, threads *OutputThreads) (bool, error) {
	if seq == 1 {
		select {
		case <-s.allowCAS:
		default:
			close(s.casEntered)
			select {
			case <-s.allowCAS:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	}
	return s.replayLinkStore.AdvanceMattermostCheckpoint(ctx, link, previous, seq, threads)
}

func TestMattermostReplacementReaderReloadsCheckpointAfterThePreviousReaderFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const server = "https://mattermost.invalid"
		source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
			ID: "room", Status: conversation.StatusStopped,
		}}
		source.publish(1, "first reply")
		source.publish(2, "next reply")
		link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
		store := &delayedRoomCheckpoint{
			replayLinkStore: replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
			casEntered:      make(chan struct{}), allowCAS: make(chan struct{}),
			readCaptured: make(chan delivery.Checkpoint, 1), returnRead: make(chan struct{}),
		}
		w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
		var member atomic.Bool
		member.Store(true)
		var sent []string
		var previous *roomReader
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			reply := func(value any) (*http.Response, error) {
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
			}
			switch req.URL.Path {
			case "/api/v4/channels/channel":
				return reply(channel{ID: "channel", Type: "P"})
			case "/api/v4/channels/channel/members/new-owner":
				if !member.Load() {
					previous.Cancel()
					return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
				}
				return reply(nil)
			case "/api/v4/channels/channel/members/new-bot":
				return reply(nil)
			case "/api/v4/channels/channel/posts":
				return reply(receiptPage())
			case "/api/v4/config/client":
				return reply(map[string]string{"MaxPostSize": "16383"})
			case "/api/v4/posts":
				var p post
				if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
					return nil, err
				}
				sent = append(sent, p.Message)
				if len(sent) == 1 {
					// Expire the authorization cache before the next
					// event is attempted. No second POST has been sent.
					time.Sleep(membershipRecheckPeriod)
				}
				p.ID = "post"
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
		previous = r.output.Reader
		<-store.casEntered
		if reads := store.readCount.Load(); reads != 1 {
			t.Fatalf("first reader loaded the checkpoint %d times, want once", reads)
		}
		store.holdNextRead.Store(true)
		resumed := make(chan error, 1)
		go func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			resumed <- w.resumeReader(t.Context(), r, link)
		}()
		stale := inboundReceive(t, store.readCaptured)
		member.Store(false)
		close(store.allowCAS)
		<-previous.Done
		confirmed, err := store.replayLinkStore.MattermostCheckpoint(t.Context(), link)
		if err != nil || stale.Seq != 0 || confirmed.Seq != 1 || previous.Drained() ||
			w.outputPaused(link) || !slices.Equal(sent, []string{"first reply"}) {
			t.Fatalf("window not reached: stale=%+v confirmed=%+v drained=%t paused=%t writes=%q err=%v",
				stale, confirmed, previous.Drained(), w.outputPaused(link), sent, err)
		}
		member.Store(true)
		close(store.returnRead)
		if err := inboundReceive(t, resumed); err != nil {
			t.Fatal(err)
		}
		if r.output.Reader == nil || r.output.Reader == previous {
			t.Fatal("reader was not replaced")
		}
		<-r.output.Reader.Done
		confirmed, err = store.replayLinkStore.MattermostCheckpoint(t.Context(), link)
		if err != nil || confirmed.Seq != 2 || !slices.Equal(sent, []string{"first reply", "next reply"}) {
			t.Fatalf("replacement replayed a confirmed event: writes=%q checkpoint=%+v err=%v", sent, confirmed, err)
		}
	})
}
