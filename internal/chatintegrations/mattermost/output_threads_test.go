package mattermost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const threadRestartServer = "https://mattermost.invalid"

type threadRestartFixture struct {
	source        restartConversations
	store         replayLinkStore
	posts         []post
	replacement   *post
	deleted       string
	failedLookups int
	rootLookups   int
	loseThreadAck bool
	threadTries   []post
}

func newThreadRestartFixture() *threadRestartFixture {
	return &threadRestartFixture{
		source: restartConversations{current: conversation.Conversation{
			ID: "room", Status: conversation.StatusStopped,
			Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}},
		}},
		store: replayLinkStore{link: Link{Instance: linkScope(threadRestartServer), ChannelID: "channel", ConversationID: "room"},
			cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
	}
}

func (f *threadRestartFixture) roundTrip(r *http.Request) (*http.Response, error) {
	encode := func(status int, value any) (*http.Response, error) {
		body, err := json.Marshal(value)
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, err
	}
	switch r.URL.Path {
	case "/api/v4/config/client":
		return encode(200, map[string]string{"MaxPostSize": "16383"})
	case "/api/v4/channels/channel":
		return encode(200, channel{ID: "channel", Type: "P"})
	case "/api/v4/channels/channel/members/new-owner", "/api/v4/channels/channel/members/new-bot":
		return encode(200, nil)
	case "/api/v4/channels/channel/posts":
		if f.loseThreadAck && len(f.threadTries) == 1 {
			return encode(503, nil)
		}
		if f.replacement != nil && r.URL.Query().Get("before") == "" {
			return encode(200, receiptPage(*f.replacement))
		}
		return encode(200, receiptPage())
	case "/api/v4/posts":
		var p post
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			return nil, err
		}
		if p.RootID != "" && p.RootID == f.deleted {
			if f.loseThreadAck {
				f.threadTries = append(f.threadTries, p)
				if len(f.threadTries) == 1 {
					return nil, io.ErrUnexpectedEOF
				}
			}
			return encode(400, map[string]string{"id": invalidRootError})
		}
		p.ID = fmt.Sprintf("post-%d", len(f.posts)+1)
		f.posts = append(f.posts, p)
		return encode(201, p)
	case "/api/v4/posts/" + f.deleted:
		f.rootLookups++
		if f.rootLookups <= f.failedLookups {
			return encode(503, nil)
		}
		return encode(404, map[string]string{"id": missingPostError})
	}
	return nil, fmt.Errorf("unexpected Mattermost request %s %s", r.Method, r.URL.Path)
}

func (f *threadRestartFixture) deliver(t *testing.T, events ...conversation.Event) OutputCheckpoint {
	t.Helper()
	for _, event := range events {
		f.source.current.EventSeq++
		event.Seq = f.source.current.EventSeq
		f.source.events = append(f.source.events, event)
	}
	w := connectMembershipTestWorker(t, New(Dependencies{Links: &f.store, Conversations: &f.source}), threadRestartServer)
	w.client.http.Transport = fileTestTransport(f.roundTrip)
	r := w.room(f.store.link.ChannelID)
	if err := w.resumeReader(t.Context(), r, f.store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	select {
	case <-r.output.Reader.Done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for thread delivery")
	}
	saved, err := f.store.MattermostCheckpoint(t.Context(), f.store.link)
	if err != nil || !r.output.Reader.Drained() || saved.Seq != f.source.current.EventSeq {
		t.Fatalf("reader did not drain to %d: checkpoint %+v, error %v", f.source.current.EventSeq, saved, err)
	}
	return saved
}

func TestMattermostRestartsWithBothOpenThreads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		primary, peer := conversation.Primary, conversation.Peer
		saved := f.deliver(t, threadTurn(primary, "turn", "started", ""), threadTool(primary, "first-primary", "started"),
			threadTurn(peer, "turn", "started", ""), threadTool(peer, "first-peer", "started"))
		primaryRoot, peerRoot := saved.Threads.Primary.RootID, saved.Threads.Peer.RootID
		if primaryRoot == "" || peerRoot == "" || primaryRoot == peerRoot || !saved.Threads.Primary.TurnOpen || !saved.Threads.Peer.TurnOpen {
			t.Fatalf("both threads and open turns were not saved: %+v", saved.Threads)
		}
		before := len(f.posts)
		done := f.deliver(t, threadTurn(primary, "turn", "started", ""), threadTool(primary, "next-primary", "started"),
			threadTool(peer, "next-peer", "started"), threadTurn(primary, "turn", "completed", "completed"),
			threadTurn(peer, "turn", "completed", "interrupted"))
		posts := f.posts[before:]
		if len(posts) != 4 {
			t.Fatalf("restart opened a working root or lost a card: %+v", posts)
		}
		for i, want := range []struct{ root, title string }{{primaryRoot, "🔧 Read"}, {peerRoot, "🔧 Read"},
			{primaryRoot, "Done"}, {peerRoot, "Interrupted"}} {
			if got := posts[i]; got.RootID != want.root || decodeBudgetTestCard(t, got).Title != want.title {
				t.Fatalf("card %d used the wrong thread: %+v", i, got)
			}
		}
		if done.Threads.Primary != (OutputThread{}) || done.Threads.Peer != (OutputThread{}) {
			t.Fatalf("turn completion left a saved thread: %+v", done.Threads)
		}
	})
}

func TestMattermostRestartPreservesAnchorClears(t *testing.T) {
	role := conversation.Primary
	for _, tc := range []struct {
		name  string
		event conversation.Event
	}{
		{"owner input", conversation.Event{Type: conversation.EventUserInput}},
		{"idle stop", conversation.Event{Type: conversation.EventConversationStatus, Data: map[string]any{"status": "active", "reason": "idle_stopped"}}},
		{"retention gap", conversation.Event{}},
		{"new turn", threadTurn(role, "next-turn", "started", "")},
		{"turn completion", threadTurn(role, "turn", "completed", "completed")},
		{"agent wait", conversation.Event{Type: conversation.EventAgentStatus, Role: role, Data: map[string]any{"waiting": map[string]any{"cause": "capacity"}}}},
		{"agent restart", conversation.Event{Type: conversation.EventAgentStatus, Role: role, Data: map[string]any{"state": "restarting"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newThreadRestartFixture()
				before := f.deliver(t, threadTurn(role, "turn", "started", ""), threadTool(role, "first", "started"))
				if before.Threads.Primary.RootID == "" {
					t.Fatal("test did not save an anchor before the clear")
				}
				var cleared OutputCheckpoint
				if tc.event.Type == "" {
					f.source.current.EventSeq++
					cleared = f.deliver(t)
				} else {
					cleared = f.deliver(t, tc.event)
				}
				if cleared.Threads.BotID == "" || cleared.Threads.Primary.RootID != "" {
					t.Fatalf("anchor clear was not committed: %+v", cleared)
				}
				count := len(f.posts)
				f.deliver(t, threadTool(role, "next", "started"))
				posts := f.posts[count:]
				if len(posts) != 2 || posts[0].RootID != "" || posts[1].RootID != posts[0].ID || posts[0].ID == before.Threads.Primary.RootID {
					t.Fatalf("restart recovered a cleared anchor: %+v", posts)
				}
			})
		})
	}
}

func TestMattermostRestoredDeletedRootFallsBackAfterTransientRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		role := conversation.Primary
		before := f.deliver(t, threadTool(role, "first", "started"))
		f.deleted, f.failedLookups = before.Threads.Primary.RootID, 2
		if f.deleted == "" {
			t.Fatal("test did not save an anchor before deletion")
		}
		count := len(f.posts)
		after := f.deliver(t, threadTool(role, "next", "started"))
		posts := f.posts[count:]
		if f.rootLookups != 3 || len(posts) != 2 || posts[0].RootID != "" || posts[1].RootID != posts[0].ID ||
			after.Threads.Primary.RootID != posts[0].ID {
			t.Fatalf("deleted root fallback: reads=%d, new posts=%+v, checkpoint=%+v", f.rootLookups, posts, after)
		}
	})
}

func TestMattermostMarkedRepostReanchorsDeletedRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		before := f.deliver(t, threadTool(conversation.Primary, "first", "started"))
		f.deleted, f.loseThreadAck = before.Threads.Primary.RootID, true
		if f.deleted == "" {
			t.Fatal("test did not save a root before deletion")
		}
		count := len(f.posts)
		after := f.deliver(t, threadTool(conversation.Primary, "next", "started"))
		posts := f.posts[count:]
		if f.rootLookups != 1 || len(f.threadTries) != 2 || len(posts) != 2 {
			t.Fatalf("lookups=%d, rejected attempts=%+v, accepted posts=%+v", f.rootLookups, f.threadTries, posts)
		}
		if f.threadTries[0].Props[possibleDuplicateProp] != nil || f.threadTries[1].Props[possibleDuplicateProp] != true ||
			posts[0].RootID != "" || posts[0].Props[possibleDuplicateProp] != nil || posts[1].RootID != posts[0].ID ||
			posts[1].Props[possibleDuplicateProp] != true || posts[1].PendingPostID != f.threadTries[0].PendingPostID ||
			after.Threads.Primary.RootID != posts[0].ID {
			t.Fatalf("recovery did not re-anchor the same marked reply: attempts=%+v, accepted=%+v, checkpoint=%+v", f.threadTries, posts, after)
		}
	})
}

func TestMattermostRecoveredNoticeCommitsTurnClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		role := conversation.Primary
		before := f.deliver(t, threadTurn(role, "turn", "started", ""), threadTool(role, "first", "started"))
		key := deliveryWriteKey{link: f.store.link, generation: before.Generation, botID: before.Threads.BotID,
			seq: before.Seq + 1, kind: "content-refusal", part: "create/"}
		notice := markDeliveryPost(post{ID: "notice", ChannelID: f.store.link.ChannelID, UserID: key.botID}, key.marker())
		f.replacement = &notice
		count := len(f.posts)
		after := f.deliver(t, threadTurn(role, "turn", "completed", "completed"))
		if len(f.posts) != count || after.Threads.Primary != (OutputThread{}) {
			t.Fatalf("confirmed replacement did not settle the turn: posts=%v, checkpoint=%+v", f.posts[count:], after)
		}
	})
}
