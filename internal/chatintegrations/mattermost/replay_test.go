package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type replayLinkStore struct {
	Links
	mu        sync.Mutex
	link      Link
	cursor    delivery.Checkpoint
	threads   OutputThreads
	threadSeq uint64
}

func (s *replayLinkStore) MattermostLinks(_ context.Context, server string) ([]Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link.Instance == server {
		return []Link{s.link}, nil
	}
	return nil, nil
}

func (s *replayLinkStore) MattermostLink(_ context.Context, server, channel string) (Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link.Instance == server && s.link.ChannelID == channel {
		return s.link, nil
	}
	return Link{}, ErrNoLink
}

func (s *replayLinkStore) InsertMattermostLinkAt(_ context.Context, link Link, seq uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.link = link
	s.cursor = delivery.Checkpoint{Generation: "new-link", Seq: seq, Seeded: true}
	s.threads, s.threadSeq = OutputThreads{}, 0
	return nil
}

func (s *replayLinkStore) DeleteMattermostLink(_ context.Context, link Link, generation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link != s.link || generation == "" || s.cursor.Generation != generation {
		return delivery.ErrLinkChanged
	}
	s.link, s.cursor = Link{}, delivery.Checkpoint{}
	s.threads, s.threadSeq = OutputThreads{}, 0
	return nil
}

func (s *replayLinkStore) MattermostCheckpoint(_ context.Context, link Link) (OutputCheckpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link != s.link {
		return OutputCheckpoint{}, delivery.ErrLinkChanged
	}
	if s.cursor.Generation == "" {
		s.cursor.Generation = "existing-link"
	}
	checkpoint := OutputCheckpoint{Checkpoint: s.cursor}
	if s.cursor.Seeded && s.cursor.Seq == s.threadSeq {
		checkpoint.Threads = s.threads
	}
	return checkpoint, nil
}

func (s *replayLinkStore) MattermostLinkGeneration(ctx context.Context, link Link) (string, error) {
	checkpoint, err := s.MattermostCheckpoint(ctx, link)
	return checkpoint.Generation, err
}

func (s *replayLinkStore) AdvanceMattermostCheckpoint(_ context.Context, link Link, previous delivery.Checkpoint, seq uint64, threads *OutputThreads) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link != s.link || previous.Generation != s.cursor.Generation {
		return false, delivery.ErrLinkChanged
	}
	if previous != s.cursor {
		return false, nil
	}
	s.cursor.Seq, s.cursor.Seeded = seq, true
	if threads != nil {
		s.threads, s.threadSeq = *threads, seq
	}
	return true, nil
}

func TestMattermostReplayDrainsSavedCheckpointThroughTerminal(t *testing.T) {
	posts := make(chan post, 4)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/channel/posts":
			_ = reply.Encode(receiptPage())
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/channels/channel":
			_ = reply.Encode(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
			out.WriteHeader(http.StatusOK)
		case "/api/v4/posts":
			var sent post
			if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&sent) != nil {
				t.Errorf("invalid Mattermost post: %s %s", req.Method, req.URL.Path)
			}
			posts <- sent
			_ = reply.Encode(post{ID: sent.PendingPostID})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	t.Cleanup(server.Close)
	source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
		ID: "room", Status: conversation.StatusStopped, EventSeq: 3,
	}}
	source.publish(1, "Already delivered")
	source.publish(2, "During the outage")
	source.publish(3, "Terminal tail")
	store := &replayLinkStore{link: Link{Instance: linkScope(server.URL), ChannelID: "channel", ConversationID: "room"},
		cursor: delivery.Checkpoint{Generation: "link-1", Seq: 1, Seeded: true}}
	w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server.URL)
	w.outputPacer = delivery.NewPacer(mattermostPostInterval, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := w.room(store.link.ChannelID)
	if err := w.resumeReader(ctx, r, store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	reader := r.output.Reader
	select {
	case <-reader.Done:
	case <-ctx.Done():
		t.Fatal("reader did not drain the terminal tail")
	}
	if !reader.Drained() || w.outputPaused(store.link) || store.cursor.Seq != 3 {
		t.Fatalf("replay drained=%v, paused=%v, checkpoint=%+v", reader.Drained(), w.outputPaused(store.link), store.cursor)
	}
	if err := w.resumeReader(ctx, r, store.link); err != nil || r.output.Reader != reader {
		t.Fatalf("finished terminal reader was replaced: %v", err)
	}
	var texts []string
	for len(posts) > 0 {
		sent := <-posts
		if sent.ChannelID != store.link.ChannelID || sent.PendingPostID == "" {
			t.Fatalf("invalid replay post: %+v", sent)
		}
		texts = append(texts, strings.TrimPrefix(sent.Message, "**Primary**\n\n"))
	}
	if !slices.Equal(texts, []string{"During the outage", "Terminal tail"}) || len(source.reads) == 0 || source.reads[0] != 1 {
		t.Fatalf("replayed texts=%q, read cursors=%v", texts, source.reads)
	}
}

func TestReplayWriteRevalidatesLinkAndRoomMembershipBeforeRPC(t *testing.T) {
	var member atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v4/channels/channel":
			_ = json.NewEncoder(out).Encode(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/new-bot":
			out.WriteHeader(http.StatusOK)
		case "/api/v4/channels/channel/members/new-owner":
			if !member.Load() {
				http.NotFound(out, req)
			}
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	t.Cleanup(server.Close)
	w := connectMembershipTestWorker(t, New(Dependencies{}), server.URL)
	store := &replayLinkStore{link: Link{Instance: w.server, ChannelID: "channel", ConversationID: "room"},
		cursor: delivery.Checkpoint{Generation: "link-1", Seeded: true}}
	authority := outputAuthority{worker: w, checkpoints: roomCheckpoints{store: store, link: store.link},
		generation: store.cursor.Generation, owner: w.boundUser()}
	pacer := delivery.NewPacer(0, nil)
	var writes int
	write := func(context.Context) error { writes++; return nil }
	member.Store(true)
	if err := pacer.Write(t.Context(), authority.check, write); err != nil {
		t.Fatal(err)
	}
	store.cursor.Generation = "link-2"
	if err := pacer.Write(t.Context(), authority.check, write); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("same channel and room with a replaced generation returned %v", err)
	}
	authority.generation = store.cursor.Generation
	authority.verifiedTo.Store(0)
	member.Store(false)
	if err := pacer.Write(t.Context(), authority.check, write); !errors.Is(err, errRoomAccessDenied) || writes != 1 {
		t.Fatalf("revoked membership returned %v after %d writes", err, writes)
	}
}
