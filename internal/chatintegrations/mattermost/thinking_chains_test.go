package mattermost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/anchorplacement/placementtest"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestMattermostUsesSharedAnchorBoundaries(t *testing.T) {
	fixture := placementtest.LoadBoundaries[conversation.Event](t, "../../../testdata/anchor-boundaries.json")
	f := newThreadRestartFixture()
	w := connectMembershipTestWorker(t, New(Dependencies{}), threadRestartServer)
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPut {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return f.roundTrip(req)
	})
	sender := testEventSender(w, f.store.link.ChannelID)
	posts := make(map[uint64]post)
	for _, event := range fixture.Events {
		before := len(f.posts)
		if got := sender.SendEvent(t.Context(), f.source.current, event); got.Outcome != delivery.Delivered && got.Outcome != delivery.Ignored {
			t.Fatalf("event %d: %+v", event.Seq, got)
		}
		if len(f.posts) > before {
			posts[event.Seq] = f.posts[len(f.posts)-1]
		}
	}
	for _, tool := range fixture.ToolAnchors {
		want := posts[tool.AnchorSeq].ID
		if kind := fixture.Events[tool.AnchorSeq-1].Type; kind == conversation.EventAgentTool {
			want = posts[tool.AnchorSeq].RootID
		}
		if got := posts[tool.Seq].RootID; got == "" || got != want {
			t.Errorf("tool %d used post %q, want %q", tool.Seq, got, want)
		}
	}
	if posts[7].RootID == posts[1].ID || posts[7].RootID == posts[5].ID {
		t.Fatal("replacement did not open its own Working root")
	}
}

func TestMattermostThinkingChainFixtures(t *testing.T) {
	var fixture struct {
		Transparent []string `json:"transparent_event_types"`
		Cases       []struct {
			Name   string
			Events []conversation.Event
			Chains [][]uint64
		}
	}
	data, err := os.ReadFile("../../../testdata/thinking-chains.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixture); err != nil || len(fixture.Cases) == 0 {
		t.Fatalf("could not read Thinking fixture: %v", err)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				seqByText := make(map[string]uint64)
				for _, event := range tc.Events {
					if event.Type == conversation.EventAgentReasoning {
						seqByText[eventText(event, "text")] = event.Seq
					} else if (event.AnchorEvent().Kind == anchorplacement.Telemetry) != slices.Contains(fixture.Transparent, event.Type) {
						t.Fatalf("event %s does not match fixture transparency", event.Type)
					}
				}
				f := newThreadRestartFixture()
				f.deliver(t, tc.Events...)
				roots := make(map[string]int)
				var chains [][]uint64
				for _, p := range f.posts {
					if p.Props["attachments"] == nil {
						continue
					}
					card := decodeBudgetTestCard(t, p)
					if card.Title != "Thinking" {
						continue
					}
					seq, ok := seqByText[card.Text]
					if !ok {
						t.Fatalf("unexpected Thinking post: %q", card.Text)
					}
					if p.RootID == "" {
						roots[p.ID] = len(chains)
						chains = append(chains, []uint64{seq})
					} else if chain, found := roots[p.RootID]; found {
						chains[chain] = append(chains[chain], seq)
					} else {
						t.Fatalf("Thinking %d was posted under unrelated root %q", seq, p.RootID)
					}
				}
				if !reflect.DeepEqual(chains, tc.Chains) {
					t.Fatalf("Thinking chains = %v, want %v", chains, tc.Chains)
				}
			})
		})
	}
}

func TestMattermostThinkingRoutesToolsAndTurnResults(t *testing.T) {
	primary, peer := conversation.Primary, conversation.Peer
	peerThinking := testThinking(2)
	peerThinking.Role = peer
	for _, tc := range []struct {
		name   string
		events []conversation.Event
		posts  []string
		roots  []int // 0 is top-level, otherwise the one-based index of the root
	}{
		{
			name: "tool first uses Working before Thinking takes over",
			events: []conversation.Event{
				threadTool(primary, "first", "started"), testThinking(2), threadTool(primary, "second", "started"),
			},
			posts: []string{"Working…", "🔧 Read", "Thinking", "🔧 Read"},
			roots: []int{0, 1, 0, 3},
		},
		{
			name: "two Thinking then three tools then one Thinking then four tools",
			events: []conversation.Event{
				testThinking(1), testThinking(2), threadTool(primary, "a", "started"), threadTool(primary, "b", "started"),
				threadTool(primary, "c", "started"), testThinking(6), threadTool(primary, "d", "started"),
				threadTool(primary, "e", "started"), threadTool(primary, "f", "started"), threadTool(primary, "g", "started"),
			},
			posts: []string{"Thinking", "Thinking", "🔧 Read", "🔧 Read", "🔧 Read", "Thinking", "🔧 Read", "🔧 Read", "🔧 Read", "🔧 Read"},
			roots: []int{0, 1, 1, 1, 1, 0, 6, 6, 6, 6},
		},
		{
			name: "each role keeps its own anchor and Peer text stays in its thread",
			events: []conversation.Event{
				testThinking(1), peerThinking, threadText(peer, "Peer answer"),
				threadTool(primary, "p", "started"), threadTool(peer, "q", "started"),
				threadTurn(primary, "turn", "completed", "completed"), threadTurn(peer, "turn", "completed", "interrupted"),
			},
			posts: []string{"Thinking", "Thinking", "Peer answer", "🔧 Read", "🔧 Read", "Done", "Interrupted"},
			roots: []int{0, 0, 2, 1, 2, 1, 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newThreadRestartFixture()
				f.deliver(t, tc.events...)
				if len(f.posts) != len(tc.posts) {
					t.Fatalf("got %d posts, want %d: %+v", len(f.posts), len(tc.posts), f.posts)
				}
				for i, p := range f.posts {
					title := p.Message
					if p.Props["attachments"] != nil {
						title = decodeBudgetTestCard(t, p).Title
					}
					root := ""
					if index := tc.roots[i]; index > 0 {
						root = f.posts[index-1].ID
					}
					if !strings.HasSuffix(title, tc.posts[i]) || p.RootID != root {
						t.Errorf("post %d = %q under %q, want %q under %q", i+1, title, p.RootID, tc.posts[i], root)
					}
				}
			})
		})
	}
}

func TestMattermostThinkingAnchorPersistsForToolsAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		before := f.deliver(t, testThinking(1))
		root := f.posts[0].ID
		if root == "" || before.Threads.Primary.RootID != root {
			t.Fatalf("Thinking root %q was not checkpointed: %+v", root, before)
		}
		after := f.deliver(t, threadTool(conversation.Primary, "after-restart", "started"))
		if len(f.posts) != 2 || f.posts[1].RootID != root || after.Threads.Primary.RootID != root {
			t.Fatalf("tool did not use the acknowledged Thinking root: posts=%+v, checkpoint=%+v", f.posts, after)
		}
	})
}

func TestMattermostThinkingKeepsEarlierToolEditTarget(t *testing.T) {
	f := newThreadRestartFixture()
	w := connectMembershipTestWorker(t, New(Dependencies{}), threadRestartServer)
	var patches []string
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPut {
			patches = append(patches, req.URL.Path)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return f.roundTrip(req)
	})
	sender := testEventSender(w, f.store.link.ChannelID)
	for _, event := range []conversation.Event{
		threadTool(conversation.Primary, "invocation", "started"), testThinking(2),
		threadTool(conversation.Primary, "invocation", "completed"), threadTool(conversation.Primary, "next", "started"),
	} {
		if got := sender.SendEvent(t.Context(), f.source.current, event); got.Outcome != delivery.Delivered {
			t.Fatalf("event %s: %+v", event.Type, got)
		}
	}
	if len(f.posts) != 4 || f.posts[1].RootID != f.posts[0].ID || f.posts[2].RootID != "" ||
		f.posts[3].RootID != f.posts[2].ID || !slices.Equal(patches, []string{"/api/v4/posts/" + f.posts[1].ID + "/patch"}) {
		t.Fatalf("tool completion changed threads: posts=%+v, patches=%v", f.posts, patches)
	}
}

func TestMattermostThinkingRerootsOnlyAfterExactDeletion(t *testing.T) {
	f := newThreadRestartFixture()
	w := connectMembershipTestWorker(t, New(Dependencies{}), threadRestartServer)
	var attempts []post
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			var candidate post
			if err := json.Unmarshal(body, &candidate); err != nil {
				return nil, err
			}
			attempts = append(attempts, candidate)
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		return f.roundTrip(req)
	})
	sender := testEventSender(w, f.store.link.ChannelID)
	sender.generation = f.store.cursor.Generation
	sender.routes = &threadRoutes{}
	sink := replaySink{eventSender: &sender, key: deliveryWriteKey{
		link: f.store.link, generation: sender.generation, botID: w.config.BotID,
	}, writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt)}}
	send := func(seq uint64, want delivery.Outcome) {
		t.Helper()
		if result := sink.SendEvent(t.Context(), f.source.current, testThinking(seq)); result.Outcome != want {
			t.Fatalf("Thinking %d: %+v, want outcome %v", seq, result, want)
		}
		if want == delivery.Delivered {
			sink.writes.settledThrough(seq)
		}
	}

	send(1, delivery.Delivered)
	f.deleted, f.failedLookups = f.posts[0].ID, 1
	send(2, delivery.Unconfirmed)
	if len(f.posts) != 1 || sender.placement.ThinkingAnchor(testThinking(2).AnchorEvent()) != f.deleted || sender.placement.Anchor(conversation.Primary) != f.deleted {
		t.Fatalf("inconclusive root read changed the anchor: posts=%v, root=%q", f.posts, sender.placement.ThinkingAnchor(testThinking(2).AnchorEvent()))
	}
	send(2, delivery.Delivered)
	send(3, delivery.Delivered)
	if len(attempts) != 5 || attempts[1].RootID != f.deleted || attempts[2].RootID != f.deleted ||
		attempts[3].RootID != "" || attempts[4].RootID != f.posts[1].ID ||
		attempts[1].PendingPostID == "" || attempts[1].PendingPostID != attempts[3].PendingPostID ||
		f.rootLookups != 2 || sender.routes.role(f.deleted).Valid() || sender.placement.Anchor(conversation.Primary) != f.posts[1].ID {
		t.Fatalf("unexpected Thinking fallback: writes=%v, root reads=%d", attempts, f.rootLookups)
	}
}

func TestMattermostThinkingColdReplaySettlesAcknowledgedReplyInPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		f.source.events = []conversation.Event{testThinking(1), testThinking(2)}
		f.source.current.EventSeq = 2
		link := f.store.link
		w := connectMembershipTestWorker(t, New(Dependencies{Links: &f.store, Conversations: &f.source}), threadRestartServer)
		var lostReply post
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			response, err := f.roundTrip(req)
			if err == nil && req.Method == http.MethodPost && len(f.posts) == 2 {
				lostReply = f.posts[1]
				lostReply.UserID = w.config.BotID
				response.Body.Close()
				return nil, io.ErrUnexpectedEOF
			}
			return response, err
		})
		r := w.room(link.ChannelID)
		if err := w.resumeReader(t.Context(), r, link); err != nil {
			t.Fatal(err)
		}
		defer r.output.Stop()
		synctest.Wait()
		saved, err := f.store.MattermostCheckpoint(t.Context(), link)
		if err != nil || saved.Seq != 1 || lostReply.ID == "" || lostReply.RootID != f.posts[0].ID {
			t.Fatalf("unacknowledged reply advanced or misplaced: checkpoint=%+v, reply=%+v, err=%v", saved, lostReply, err)
		}

		r.output.Stop()
		f.replacement = &lostReply // the channel history retained the original reply
		finished := f.deliver(t, threadTool(conversation.Primary, "next", "started"), testThinking(4))
		if finished.Seq != 4 || len(f.posts) != 4 || f.posts[2].RootID != f.posts[0].ID || f.posts[3].RootID != "" ||
			decodeBudgetTestCard(t, f.posts[3]).Text != "Thinking content 4" || finished.Threads.Primary.RootID != f.posts[3].ID {
			t.Fatalf("cold replay duplicated the reply or used it as a root: cursor=%+v, posts=%v", finished, f.posts)
		}
	})
}

func TestMattermostThinkingStartsFreshAfterRestartOrRelink(t *testing.T) {
	for _, relink := range []bool{false, true} {
		t.Run(fmt.Sprintf("relink=%t", relink), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newThreadRestartFixture()
				before := f.deliver(t, testThinking(1), testThinking(2))
				if len(f.posts) != 2 || f.posts[1].RootID != f.posts[0].ID {
					t.Fatalf("initial run = %+v", f.posts)
				}
				if relink {
					link := f.store.link
					if err := f.store.DeleteMattermostLink(t.Context(), link, before.Generation); err != nil {
						t.Fatal(err)
					}
					if err := f.store.InsertMattermostLinkAt(t.Context(), link, before.Seq); err != nil {
						t.Fatal(err)
					}
					f.deliver(t, threadTool(conversation.Primary, "first-on-new-link", "started"))
					if len(f.posts) != 4 || f.posts[2].RootID != "" || f.posts[3].RootID != f.posts[2].ID {
						t.Fatalf("relinked reader reused the old thread for a tool: posts=%+v", f.posts)
					}
				}
				count := len(f.posts)
				f.deliver(t, testThinking(3), testThinking(4))
				if len(f.posts) != count+2 || f.posts[count].RootID != "" || f.posts[count+1].RootID != f.posts[count].ID {
					t.Fatalf("new reader reused the old Thinking root: posts=%+v", f.posts)
				}
			})
		})
	}
}

func testThinking(seq uint64) conversation.Event {
	return conversation.Event{Seq: seq, Type: conversation.EventAgentReasoning, Role: conversation.Primary,
		TurnID: "turn", Generation: 1, Data: map[string]any{"text": fmt.Sprintf("Thinking content %d", seq)}}
}
