package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestMattermostColdReaderRepostsUnprovenHeadAndDrains(t *testing.T) {
	for _, tc := range []struct {
		name           string
		brokenBody     bool
		lostRepost     bool
		rateLimit      bool
		refused        bool
		incompleteRows int
	}{
		{name: "proof timeout"},
		{name: "broken proof body and broken repost acknowledgement", brokenBody: true, lostRepost: true},
		{name: "provider rate limits the marked repost", rateLimit: true},
		{name: "provider refuses the marked repost", refused: true},
		{name: "incomplete short history page", incompleteRows: 1},
		{name: "incomplete full history page", incompleteRows: deliveryLookupPageSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "https://mattermost.invalid"
				source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
					ID: "room", Status: conversation.StatusStopped,
				}}
				source.publish(41, "already delivered")
				source.publish(42, "head with no saved acknowledgment")
				source.publish(43, "following event")
				now := time.Now()
				source.events[1].At = now
				page := channelPostList{Posts: map[string]post{}}
				for i := range tc.incompleteRows {
					id := fmt.Sprint(i + 1)
					p := post{ID: id}
					if tc.incompleteRows > 1 {
						p.ChannelID, p.UserID = "channel", "member"
						p.CreateAt = now.Add(-time.Duration(i) * time.Minute).UnixMilli()
						if i == 0 {
							p.UserID = ""
						}
					}
					page.Order = append(page.Order, id)
					page.Posts[id] = p
				}
				link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
				// The existing Mongo record has a generation and delivered_seq of
				// 41. A fresh worker recreates recovery for the first unread event.
				store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "saved-link", Seq: 41, Seeded: true}}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
				w.outputPacer = delivery.NewPacer(0, nil)
				reads := 0
				var sent []post
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/channels/channel":
						return receiptResponse(t, channel{ID: "channel", Type: "P"}), nil
					case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
						return receiptResponse(t, nil), nil
					case "/api/v4/config/client":
						return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
					case "/api/v4/channels/channel/posts":
						reads++
						if tc.incompleteRows > 0 {
							return receiptResponse(t, page), nil
						}
						if tc.brokenBody {
							return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"order":`))}, nil
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					case "/api/v4/posts":
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							t.Fatal(err)
						}
						sent = append(sent, p)
						if len(sent) == 1 {
							if tc.lostRepost {
								return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(`{"id":`))}, nil
							}
							if tc.refused {
								return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
							}
							if tc.rateLimit {
								return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody,
									Header: http.Header{"Retry-After": {"1"}}}, nil
							}
						}
						p.ID = p.PendingPostID
						return receiptResponse(t, p), nil
					default:
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				r := w.room(link.ChannelID)
				if err := w.resumeReader(ctx, r, link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				select {
				case <-r.output.Reader.Done:
				case <-ctx.Done():
					t.Fatal("reader stayed on the unproved head")
				}
				if tc.incompleteRows != 0 && len(sent) > 0 && sent[0].Props[possibleDuplicateProp] != true {
					t.Fatal("incomplete history authorized an unmarked send")
				}
				cursor, err := store.MattermostCheckpoint(t.Context(), link)
				wantPosts := 2
				if tc.rateLimit {
					wantPosts++
				}
				// The refusal probe spends its two reads. The post gets
				// its own readback before its receipt can be marked.
				if reads != 3 || err != nil || cursor.Seq != 43 || len(sent) != wantPosts {
					t.Fatalf("reads=%d checkpoint=%+v posts=%+v err=%v", reads, cursor, sent, err)
				}
				for _, repost := range sent[:len(sent)-1] {
					if repost.Message != "head with no saved acknowledgment" || repost.Props[possibleDuplicateProp] != true ||
						repost.PendingPostID != sent[0].PendingPostID {
						t.Fatalf("unexpected marked retry: %+v", repost)
					}
				}
				if following := sent[len(sent)-1]; following.Message != "following event" || following.Props[possibleDuplicateProp] != nil {
					t.Fatalf("unexpected following event: %+v", following)
				}
			})
		})
	}
}

func TestMattermostWarmMultipartMarksOnlyUnprovenPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newThreadRestartFixture()
		f.source.wake = make(chan struct{})
		f.source.current.Participants = nil
		f.source.publish(1, "ok")
		f.source.publish(2, "abcdef")
		f.source.publish(3, "go")
		link := f.store.link
		w := connectMembershipTestWorker(t, New(Dependencies{Links: &f.store, Conversations: &f.source}), threadRestartServer)
		w.outputPacer = delivery.NewPacer(0, nil)
		var sent []post
		second, third, proofFailures := 0, 0, 0
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v4/config/client":
				return receiptResponse(t, map[string]string{"MaxPostSize": "2"}), nil
			case "/api/v4/channels/channel/posts":
				if second == 1 {
					proofFailures++
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				return receiptResponse(t, receiptPage()), nil
			case "/api/v4/posts":
				var p post
				if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
					return nil, err
				}
				sent = append(sent, p)
				switch p.Message {
				case "cd":
					second++
					if second == 1 {
						return nil, errors.New("lost second-part acknowledgment")
					}
				case "ef":
					third++
					if third == 1 {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
					}
				}
				p.ID = p.PendingPostID
				return receiptResponse(t, p), nil
			default:
				return f.roundTrip(req)
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		r := w.room(link.ChannelID)
		if err := w.resumeReader(ctx, r, link); err != nil {
			t.Fatal(err)
		}
		defer r.output.Stop()
		select {
		case <-r.output.Reader.Done:
		case <-ctx.Done():
			t.Fatal("reader did not drain the warm multipart event")
		}
		cp, err := f.store.MattermostCheckpoint(t.Context(), link)
		want := []string{"ok", "ab", "cd", "cd", "ef", "ef", "go"}
		if err != nil || cp.Seq != 3 || len(sent) != len(want) || proofFailures != deliveryProofAttempts {
			t.Fatalf("checkpoint=%+v, posts=%+v, failed proofs=%d, err=%v", cp, sent, proofFailures, err)
		}
		for i, p := range sent {
			if p.Message != want[i] || (p.Props[possibleDuplicateProp] == true) != (i == 3) {
				t.Fatalf("write %d = %+v, want %q with duplicate mark=%t", i, p, want[i], i == 3)
			}
		}
		if sent[2].PendingPostID != sent[3].PendingPostID || sent[4].PendingPostID != sent[5].PendingPostID {
			t.Fatal("a retry changed its part's delivery identity")
		}
	})
}

func TestMattermostFilteredColdHeadsDoNotProbeHistory(t *testing.T) {
	for _, tc := range []struct {
		name       string
		head       []conversation.Event
		checkpoint uint64
	}{
		{name: "hidden tool start and completion", head: []conversation.Event{
			threadTool(conversation.Primary, "hidden", "started"), threadTool(conversation.Primary, "hidden", "completed")}},
		{name: "cold completion of a hidden tool", checkpoint: 1, head: []conversation.Event{
			threadTool(conversation.Primary, "hidden", "started"), threadTool(conversation.Primary, "hidden", "completed")}},
		{name: "hidden Peer text", head: []conversation.Event{threadText(conversation.Peer, "hidden text")}},
		{name: "successful delivery with no partner card", head: []conversation.Event{
			{Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "original"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "https://mattermost.invalid"
				source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
					ID: "room", Status: conversation.StatusStopped,
				}}
				for i, event := range tc.head {
					event.Seq = uint64(i + 1)
					source.events = append(source.events, event)
				}
				following := uint64(len(tc.head)) + 1
				source.publish(following, "Primary proceeds")
				missingOriginal := make(chan error, 1)
				missingOriginal <- errors.New("original lookup unavailable")
				messages := deliveryOutcomeMessages{Conversations: source, readFailures: missingOriginal}
				link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
				store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "saved-link", Seeded: true, Seq: tc.checkpoint}}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: messages}), server)
				w.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools})
				var posted []post
				historyReads := 0
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/config/client":
						return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
					case "/api/v4/channels/channel":
						return receiptResponse(t, channel{ID: "channel", Type: "P"}), nil
					case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
						return receiptResponse(t, nil), nil
					case "/api/v4/channels/channel/posts":
						historyReads++
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
					case "/api/v4/posts":
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							return nil, err
						}
						p.ID = p.PendingPostID
						posted = append(posted, p)
						return receiptResponse(t, p), nil
					default:
						t.Errorf("unexpected provider request: %s %s", req.Method, req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				r := w.room(link.ChannelID)
				if err := w.resumeReader(ctx, r, link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				select {
				case <-r.output.Reader.Done:
				case <-ctx.Done():
					t.Fatal("filtered head parked the following Primary event")
				}
				cp, err := store.MattermostCheckpoint(t.Context(), link)
				if err != nil || cp.Seq != following || historyReads != 0 || len(missingOriginal) != 1 || len(posted) != 1 ||
					posted[0].Message != "Primary proceeds" || posted[0].Props[possibleDuplicateProp] != nil {
					t.Fatalf("checkpoint=%+v history reads=%d rejected lookup count=%d posts=%+v err=%v", cp, historyReads, 1-len(missingOriginal), posted, err)
				}
			})
		})
	}
}

func TestMattermostPlannedShutdownSettlesTheAdmittedHead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leaseLost bool
		want      uint64
	}{
		{name: "valid lease", want: 1},
		{name: "lease lost after planned stop", leaseLost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const server = "https://mattermost.invalid"
			source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
				ID: "room", Status: conversation.StatusStopped,
			}}
			source.publish(1, "in flight")
			source.publish(2, "next event")
			link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
			store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "saved-link", Seeded: true}}
			w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
			lease, revoke := context.WithCancel(w.ctx)
			defer revoke()
			parent, shutdown := delivery.WithShutdownDrain(lease)
			defer shutdown()
			w.ctx = parent
			sent := 0
			var revoked atomic.Bool
			w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
				if revoked.Load() {
					t.Errorf("provider RPC after lease loss: %s %s", req.Method, req.URL.Path)
					return nil, errors.New("provider RPC after lease loss")
				}
				switch req.URL.Path {
				case "/api/v4/channels/channel":
					return receiptResponse(t, channel{ID: "channel", Type: "P"}), nil
				case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
					return receiptResponse(t, nil), nil
				case "/api/v4/config/client":
					return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
				case "/api/v4/channels/channel/posts":
					shutdown()
					if tc.leaseLost {
						revoke()
						revoked.Store(true)
					}
					return receiptResponse(t, receiptPage()), nil
				case "/api/v4/posts":
					sent++
					var p post
					if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
						return nil, err
					}
					p.ID = p.PendingPostID
					return receiptResponse(t, p), nil
				default:
					return nil, errors.New("unexpected request")
				}
			})
			r := w.room(link.ChannelID)
			if err := w.resumeReader(t.Context(), r, link); err != nil {
				t.Fatal(err)
			}
			defer r.output.Stop()
			select {
			case <-r.output.Reader.Done:
			case <-time.After(5 * time.Second):
				t.Fatal("reader did not stop")
			}
			if cp, err := store.MattermostCheckpoint(t.Context(), link); err != nil || cp.Seq != tc.want || sent != int(tc.want) {
				t.Fatalf("shutdown checkpoint=%+v posts=%d err=%v", cp, sent, err)
			}
			if w.authorized("new-owner") {
				t.Fatal("shutdown still admits owner commands")
			}
		})
	}
}

func TestMattermostEditHeadContinuesWhenExactReadIsBroken(t *testing.T) {
	for _, failure := range []string{"live edit", "saved edit", "saved root timeout", "saved root invalid metadata"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "https://mattermost.invalid"
				start := conversation.Event{Seq: 1, ConversationID: "room", Role: conversation.Primary,
					Type: conversation.EventAgentTool, Agent: "claude", Generation: 1, ExecutionID: "exec", TurnID: "turn",
					Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Shell"}}
				done := start
				done.Seq = 2
				done.Data = map[string]any{"phase": "completed", "tool_id": "tool", "name": "Shell", "output": "result saved"}
				source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
					ID: "room", Status: conversation.StatusStopped, EventSeq: 2,
				}, events: []conversation.Event{start, done}}
				source.publish(3, "following event")
				link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
				store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "saved-link", Seeded: true}}
				var savedTool, savedRoot post
				setupPosts := 2
				brokenTarget := ""
				if failure != "live edit" {
					store.cursor.Seq = 1 // The start was posted before the worker restarted.
					key := toolCardKey(start.AnchorEvent().Tool)
					key.ConversationID = link.ConversationID
					savedTool = post{ID: "saved-card", RootID: "saved-root", ChannelID: link.ChannelID, UserID: "new-bot",
						Props: map[string]any{toolInvocationProp: key.invocationMarker("saved-link"), "attachments": []outputCard{newOutputCard("Shell", cardInfo)}}}
					savedRoot = post{ID: savedTool.RootID, ChannelID: link.ChannelID, UserID: "new-bot", Props: map[string]any{
						threadRoleProp: "primary", threadConversationProp: link.ConversationID, threadGenerationProp: "saved-link",
					}}
					setupPosts, brokenTarget = 0, savedTool.ID
					if strings.HasPrefix(failure, "saved root") {
						brokenTarget = savedRoot.ID
					}
				}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
				w.outputPacer = delivery.NewPacer(0, nil)
				exactReads := 0
				var sent []post
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/channels/channel":
						return receiptResponse(t, channel{ID: "channel", Type: "P"}), nil
					case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
						return receiptResponse(t, nil), nil
					case "/api/v4/config/client":
						return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
					case "/api/v4/channels/channel/posts":
						if savedTool.ID != "" {
							return receiptResponse(t, receiptPage(savedTool)), nil
						}
						return receiptResponse(t, receiptPage()), nil
					case "/api/v4/posts":
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							return nil, err
						}
						p.ID, p.UserID = p.PendingPostID, "new-bot"
						sent = append(sent, p)
						return receiptResponse(t, p), nil
					default:
						if failure == "live edit" && len(sent) == setupPosts {
							brokenTarget = sent[1].ID
						}
						if req.URL.Path == "/api/v4/posts/"+savedRoot.ID && failure == "saved edit" {
							return receiptResponse(t, savedRoot), nil
						}
						if req.Method != http.MethodGet || brokenTarget == "" || req.URL.Path != "/api/v4/posts/"+brokenTarget {
							t.Errorf("unexpected recovery request: %s %s", req.Method, req.URL.Path)
							return nil, errors.New("unexpected request")
						}
						exactReads++
						if failure == "saved root invalid metadata" {
							root := savedRoot
							root.Props = map[string]any{threadConversationProp: link.ConversationID}
							return receiptResponse(t, root), nil
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				r := w.room(link.ChannelID)
				if err := w.resumeReader(ctx, r, link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				select {
				case <-r.output.Reader.Done:
				case <-ctx.Done():
					t.Fatal("reader stayed on the edit")
				}
				cp, err := store.MattermostCheckpoint(t.Context(), link)
				if err != nil || cp.Seq != 3 || len(sent) != setupPosts+2 || exactReads != 2 {
					t.Fatalf("checkpoint=%+v, posts=%+v, proof reads=%d, err=%v", cp, sent, exactReads, err)
				}
				replacement, following := sent[setupPosts], sent[setupPosts+1]
				if cp.Generation != "saved-link" || replacement.RootID != "" || replacement.Props[possibleDuplicateProp] != true ||
					following.Message != "following event" || following.Props[possibleDuplicateProp] != nil {
					t.Fatalf("edit recovery did not publish a marked standalone update followed by normal output: %+v", sent)
				}
				card := decodeBudgetTestCard(t, replacement)
				rendered, _ := json.Marshal(card)
				if !strings.Contains(string(rendered), "result saved") {
					t.Fatalf("marked update lost the tool result: %+v", card)
				}
			})
		})
	}
}

func TestMattermostOutputAutomaticallyRecoversAccess(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		wake    bool
		partial bool
		lostAck bool
		marked  bool
	}{
		{name: "timer before first post"},
		{name: "foreign post after first chunk", wake: true, partial: true},
		{name: "bot post after lost ACK", wake: true, lostAck: true},
		{name: "marked repost refused with 403", wake: true, marked: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "https://mattermost.invalid"
				source := &roomInputConversations{
					restartConversations: &restartConversations{
						wake: make(chan struct{}), current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped},
					},
					input: make(chan conversation.SendRequest, 4),
				}
				source.publish(1, "abcd")
				link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: "room"}
				store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "link", Seeded: true}}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
				w.outputPacer = delivery.NewPacer(0, nil)
				var restored, lostOwner atomic.Bool
				var outputMu sync.Mutex
				var sent []post
				var history []post
				var notices []string
				var denied bool
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					outputMu.Lock()
					defer outputMu.Unlock()
					switch req.URL.Path {
					case "/api/v4/channels/channel":
						return receiptResponse(t, channel{ID: "channel", Name: "work", Type: "P"}), nil
					case "/api/v4/channels/channel/members/new-owner":
						if lostOwner.Load() {
							return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
						}
						fallthrough
					case "/api/v4/channels/channel/members/new-bot":
						return receiptResponse(t, nil), nil
					case "/api/v4/config/client":
						limit := "16383"
						if scenario.partial {
							limit = "2"
						}
						return receiptResponse(t, map[string]string{"MaxPostSize": limit}), nil
					case "/api/v4/channels/channel/posts":
						if scenario.marked && len(sent) == 1 {
							return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
						}
						if scenario.lostAck && len(history) != 0 && !restored.Load() {
							return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
						}
						if req.URL.Query().Get("before") != "" {
							return receiptResponse(t, receiptPage()), nil
						}
						return receiptResponse(t, receiptPage(history...)), nil
					case "/api/v4/channels/direct":
						var users []string
						if err := json.NewDecoder(req.Body).Decode(&users); err != nil || !slices.Equal(users, []string{"new-bot", "new-owner"}) {
							t.Fatalf("DM addressed to %v: %v", users, err)
						}
						return receiptResponse(t, channel{ID: "direct", Type: "D"}), nil
					case "/api/v4/posts/owner-input":
						return receiptResponse(t, post{ID: "owner-input", ChannelID: "channel", UserID: "new-owner", Message: "keep working"}), nil
					case "/api/v4/posts":
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							t.Fatal(err)
						}
						if p.ChannelID == "direct" {
							notices = append(notices, p.Message)
							p.ID = "notice"
							return receiptResponse(t, p), nil
						}
						sent = append(sent, p)
						if scenario.marked && len(sent) == 1 {
							return nil, errors.New("lost post acknowledgment")
						}
						if !restored.Load() && !scenario.lostAck && (!scenario.partial || p.Message == "cd") {
							denied = true
							return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
						}
						p.ID, p.UserID = p.PendingPostID, "new-bot"
						history = append(history, p)
						if scenario.lostAck && !restored.Load() {
							return nil, errors.New("lost post acknowledgment")
						}
						return receiptResponse(t, p), nil
					}
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				})
				observed := func() ([]post, []string, bool) {
					outputMu.Lock()
					defer outputMu.Unlock()
					return slices.Clone(sent), slices.Clone(notices), denied
				}
				r := w.room(link.ChannelID)
				if err := w.resumeReader(t.Context(), r, link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				if scenario.lostAck {
					time.Sleep(3 * time.Second)
				}
				if scenario.marked {
					time.Sleep(20 * time.Second)
				}
				synctest.Wait()
				calls, messages, deniedAccess := observed()
				if !w.outputPaused(link) || len(messages) != 1 || (!scenario.lostAck && !deniedAccess) {
					t.Fatalf("access pause=%t denied=%t notices=%q posts=%+v", w.outputPaused(link), deniedAccess, messages, calls)
				}
				if messages[0] != outputPauseNotice("~work", outputAccessDenied) {
					t.Fatalf("pause notice: %q", messages[0])
				}
				before := len(calls)
				if scenario.marked && (before != 2 || calls[0].Props[possibleDuplicateProp] != nil || calls[1].Props[possibleDuplicateProp] != true) {
					t.Fatalf("access loss did not happen on the marked repost: %+v", calls)
				}
				if cursor, _ := store.MattermostCheckpoint(t.Context(), link); cursor.Seq != 0 {
					t.Fatalf("checkpoint advanced while output paused: %+v", cursor)
				}
				w.onPost(r, post{ID: "owner-input", ChannelID: r.id, UserID: "new-owner", Message: "keep working"})
				if p := inboundReceive(t, source.input); p.Text != "keep working" {
					t.Fatalf("paused input: %+v", p)
				}
				lostOwner.Store(true)
				w.onPost(r, post{ID: "former-owner-input", ChannelID: r.id, UserID: "new-owner", Message: "do not send"})
				lostOwner.Store(false)
				calls, _, _ = observed()
				if len(source.input) != 0 || len(calls) != before {
					t.Fatal("input without membership reached the agent or resumed output")
				}
				restored.Store(true)
				w.enqueuePost(post{ID: "unrelated", ChannelID: "other", UserID: "foreign"})
				synctest.Wait()
				calls, messages, _ = observed()
				if len(calls) != before || len(messages) != 1 {
					t.Fatal("an unrelated channel resumed output")
				}
				started := time.Now()
				if scenario.wake {
					author := "foreign"
					if scenario.lostAck {
						author = "new-bot"
					}
					w.enqueuePost(post{ID: "wake", ChannelID: r.id, UserID: author})
				} else {
					time.Sleep(outputAccessProbe - time.Second)
					synctest.Wait()
					calls, _, _ = observed()
					if len(calls) != before {
						t.Fatal("the five-minute probe ran early")
					}
				}
				<-r.output.Reader.Done
				if scenario.wake && time.Since(started) != 0 {
					t.Fatalf("post did not wake the reader immediately: %s", time.Since(started))
				}
				if !r.output.Reader.Drained() || w.outputPaused(link) || len(notices) != 2 ||
					notices[1] != outputResumeNotice("~work") || len(source.input) != 0 {
					t.Fatalf("recovery paused=%t notices=%q drained=%t", w.outputPaused(link), notices, r.output.Reader.Drained())
				}
				cursor, err := store.MattermostCheckpoint(t.Context(), link)
				if err != nil || cursor.Seq != 1 {
					t.Fatalf("checkpoint after recovery: %+v %v", cursor, err)
				}
				if scenario.partial {
					if len(sent) != 3 || sent[0].Message != "ab" || sent[1].Message != "cd" ||
						sent[2].Message != "cd" || sent[1].PendingPostID != sent[2].PendingPostID {
						t.Fatalf("replay repeated or lost the acknowledged prefix: %+v", sent)
					}
				} else if scenario.marked {
					if len(sent) != 3 || sent[2].Props[possibleDuplicateProp] != true || sent[2].PendingPostID != sent[0].PendingPostID {
						t.Fatalf("restored access did not deliver the same marked post: %+v", sent)
					}
				} else if scenario.lostAck && len(sent) != 1 {
					t.Fatalf("delivered marker was posted again: %+v", sent)
				}
			})
		})
	}
}
