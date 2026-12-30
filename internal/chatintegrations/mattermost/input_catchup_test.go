package mattermost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

type historyLinks struct {
	replayLinkStore
	input           *InputPosition
	failNextAdvance error
}

func (s *historyLinks) MattermostInputPosition(_ context.Context, link Link, generation string) (*InputPosition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link != s.link || generation != s.cursor.Generation {
		return nil, delivery.ErrLinkChanged
	}
	if s.input == nil {
		return nil, nil
	}
	copy := *s.input
	return &copy, nil
}

func (s *historyLinks) AdvanceMattermostInputPosition(_ context.Context, link Link, generation string, before *InputPosition, next InputPosition) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link != s.link || generation != s.cursor.Generation || !reflect.DeepEqual(s.input, before) {
		return false, nil
	}
	if err := s.failNextAdvance; err != nil {
		s.failNextAdvance = nil
		return false, err
	}
	s.input = &next
	return true, nil
}

type historyConversation struct {
	inboundConversations
	current conversation.Conversation
	cancels chan conversation.OperationRequestInput
}

func (s historyConversation) Get(context.Context, string, string) (conversation.Conversation, error) {
	return s.current, nil
}

func (s historyConversation) RequestOperation(_ context.Context, request conversation.OperationRequestInput) (conversation.Operation, error) {
	s.cancels <- request
	return conversation.Operation{State: conversation.OperationCompleted}, nil
}

type historyMattermost struct {
	mu       sync.Mutex
	list     []post
	readback map[string]post
}

func (s *historyMattermost) put(p post) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, p)
	s.readback[p.ID] = p
}

func (s *historyMattermost) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	encode := json.NewEncoder(out).Encode
	switch req.URL.Path {
	case "/api/v4/channels/room":
		_ = encode(channel{ID: "room", Type: "P"})
	case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
	case "/api/v4/config/client":
		_ = encode(map[string]string{"MaxPostSize": "16383"})
	case "/api/v4/posts":
		_ = encode(post{ID: "published"})
	case "/api/v4/channels/room/posts":
		s.mu.Lock()
		defer s.mu.Unlock()
		query := req.URL.Query()
		anchor := s.readback[query.Get("after")].CreateAt
		limit, _ := strconv.Atoi(query.Get("per_page"))
		list := channelPostList{Posts: make(map[string]post)}
		ordered := slices.Clone(s.list)
		slices.SortStableFunc(ordered, func(a, b post) int { return cmp.Compare(a.CreateAt, b.CreateAt) })
		if query.Get("after") == "" {
			slices.Reverse(ordered)
		}
		for _, p := range ordered {
			if len(list.Order) == limit {
				break
			}
			if p.CreateAt > anchor {
				list.Order = append(list.Order, p.ID)
				list.Posts[p.ID] = p
			}
		}
		_ = encode(list)
	default:
		id, ok := strings.CutPrefix(req.URL.Path, "/api/v4/posts/")
		s.mu.Lock()
		p, found := s.readback[id]
		s.mu.Unlock()
		if ok && found {
			_ = encode(p)
		} else {
			http.NotFound(out, req)
		}
	}
}

func TestMattermostInputCatchupDoesNotStallOnAttachments(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fileStatus int
		partial    bool
		wantNotice string
	}{
		{"file service unavailable", http.StatusServiceUnavailable, false, "could not prepare the attachments"},
		{"upload deadline", 0, false, "ran out of time preparing this post"},
		{"one file refused", http.StatusNotFound, true, "no longer in Mattermost"},
	} {
		t.Run(tc.name, withVirtualTime(func(t *testing.T) {
			mm := &historyMattermost{readback: make(map[string]post)}
			notices := make(chan post, 4)
			server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/api/v4/files/bad-file/info", "/api/v4/files/good-file/info":
					id := strings.Split(req.URL.Path, "/")[4]
					if id == "bad-file" && tc.fileStatus != 0 {
						out.WriteHeader(tc.fileStatus)
						return
					}
					size := int64(4)
					_ = json.NewEncoder(out).Encode(fileInfo{ID: id, PostID: "with-file", ChannelID: "room", Name: "notes.txt", Size: &size})
				case "/api/v4/files/bad-file", "/api/v4/files/good-file":
					_, _ = out.Write([]byte("file"))
				case "/api/v4/posts":
					var p post
					if json.NewDecoder(req.Body).Decode(&p) == nil {
						notices <- p
					}
					mm.ServeHTTP(out, req)
				default:
					mm.ServeHTTP(out, req)
				}
			}))
			defer server.Close()
			link := Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"}
			links := &historyLinks{replayLinkStore: replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
				input: &InputPosition{CreateAt: 1, PostID: "anchor", After: "anchor"}}
			source := historyConversation{inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 2)},
				current: conversation.Conversation{ID: link.ConversationID, SessionID: "linked-sandbox", Status: conversation.StatusActive}}
			upload := attachmentUpload(func(_ context.Context, _, _, name string, _ []byte) (string, error) {
				if tc.partial {
					return session.AttachmentPath(name), nil
				}
				return "", context.DeadlineExceeded
			})
			worker := connectMembershipTestServer(t, New(Dependencies{Links: links, Conversations: source, Attachments: upload}), server)
			mm.put(post{ID: "anchor", ChannelID: "room", UserID: "new-bot", CreateAt: 1})
			withFile := post{ID: "with-file", ChannelID: "room", UserID: "new-owner", FileIDs: []string{"bad-file"}, CreateAt: 2}
			if tc.partial {
				withFile.Message = "Read the available file"
				withFile.FileIDs = append(withFile.FileIDs, "good-file")
			}
			mm.put(withFile)
			mm.put(post{ID: "next", ChannelID: "room", UserID: "new-owner", Message: "ordinary input", CreateAt: 3})
			worker.wakeInput(worker.room("room"), link)
			if notice := inboundReceive(t, notices); !strings.Contains(notice.Message, tc.wantNotice) || notice.ChannelID != "room" {
				t.Fatalf("failure notice = %+v", notice)
			}
			if tc.partial {
				if request := inboundReceive(t, source.input); request.Text != withFile.Message ||
					!slices.Equal(request.Attachments, []string{attachmentName("good-file", "notes.txt")}) {
					t.Fatalf("partial input = %+v", request)
				}
			}
			if request := inboundReceive(t, source.input); request.Text != "ordinary input" || request.IdempotencyKey != worker.key("message", "next") {
				t.Fatalf("next input = %+v", request)
			}
			waitInputPosition(t, links, "next")
			if len(source.input) != 0 || len(notices) != 0 {
				t.Fatal("failed input was sent or posted more than one notice")
			}
		}))
	}
}

func TestMattermostSlowCatchupGivesTheNextAttachmentItsOwnBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const server = "https://mattermost.invalid"
		const fileID = "file-a"
		link := Link{Instance: linkScope(server), ChannelID: "room", ConversationID: "room-conversation"}
		links := &historyLinks{replayLinkStore: replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
			input: &InputPosition{CreateAt: 1, PostID: "anchor", After: "anchor"}}
		source := historyConversation{inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 4)},
			current: conversation.Conversation{ID: link.ConversationID, SessionID: "linked-sandbox", Status: conversation.StatusActive}}
		upload := attachmentUpload(func(ctx context.Context, _, _, name string, data []byte) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if string(data) != "file" {
				t.Fatalf("invalid attachment bytes: %q", data)
			}
			return session.AttachmentPath(name), nil
		})
		w := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source, Attachments: upload}), server)
		posts := []post{
			{ID: "early-a", ChannelID: "room", UserID: "new-owner", CreateAt: 2, Message: "first"},
			{ID: "early-b", ChannelID: "room", UserID: "new-owner", CreateAt: 3, Message: "second"},
			{ID: "early-c", ChannelID: "room", UserID: "new-owner", CreateAt: 4, Message: "third"},
			{ID: "with-file", ChannelID: "room", UserID: "new-owner", CreateAt: 5, Message: "read this", FileIDs: []string{fileID}},
		}
		refusals := 0
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v4/channels/room":
				return receiptResponse(t, channel{ID: "room", Type: "P"}), nil
			case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
				return receiptResponse(t, nil), nil
			case "/api/v4/channels/room/posts":
				return receiptResponse(t, receiptPage(posts...)), nil
			case "/api/v4/files/" + fileID + "/info":
				select {
				case <-time.After(5 * time.Second):
					size := int64(4)
					return receiptResponse(t, fileInfo{ID: fileID, PostID: "with-file", ChannelID: "room", Name: "notes.txt", Size: &size}), nil
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case "/api/v4/files/" + fileID:
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("file"))}, nil
			case "/api/v4/posts":
				refusals++
				return receiptResponse(t, post{ID: "notice", ChannelID: "room"}), nil
			}
			for i, p := range posts {
				if req.URL.Path == "/api/v4/posts/"+p.ID {
					if i < 3 {
						time.Sleep(9 * time.Second)
					}
					return receiptResponse(t, p), nil
				}
			}
			return nil, errors.New("unexpected request")
		})
		// The backlog leaves three seconds, less than the valid file read.
		w.readChannelInput(w.room(link.ChannelID), post{}, links)
		if len(source.input) != len(posts) || refusals != 0 {
			t.Fatalf("valid attachment did not reach the agent after the backlog: inputs=%d refusals=%d", len(source.input), refusals)
		}
		for i := range posts {
			got := <-source.input
			if got.Text != posts[i].Message {
				t.Fatalf("input %d was out of order: %+v", i, got)
			}
			if i == len(posts)-1 && (!slices.Equal(got.Attachments, []string{attachmentName(fileID, "notes.txt")}) ||
				got.IdempotencyKey != w.key("message", "with-file")) {
				t.Fatalf("attachment lost its contents or identity: %+v", got)
			}
		}
		position, err := links.MattermostInputPosition(t.Context(), link, "generation")
		if err != nil || position == nil || position.PostID != "with-file" {
			t.Fatalf("attachment did not settle its cursor: %+v, %v", position, err)
		}
	})
}

func TestMattermostAmbiguousInputFailureNoticeAdvancesCursor(t *testing.T) {
	testMattermostInputFailureNotice(t, false)
}

func TestMattermostFailedInputCursorWriteDoesNotPostRefusal(t *testing.T) {
	testMattermostInputFailureNotice(t, true)
}

func testMattermostInputFailureNotice(t *testing.T, failFirstAdvance bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const server = "https://mattermost.invalid"
		link := Link{Instance: linkScope(server), ChannelID: "room", ConversationID: "room-conversation"}
		links := &historyLinks{replayLinkStore: replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
			input: &InputPosition{CreateAt: 1, PostID: "anchor", After: "anchor"}}
		if failFirstAdvance {
			links.failNextAdvance = errors.New("input position write unavailable")
		}
		source := historyConversation{inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 4)},
			current: conversation.Conversation{ID: link.ConversationID, SessionID: "linked-sandbox", Status: conversation.StatusActive}}
		var uploads, notices int
		upload := attachmentUpload(func(_ context.Context, _, _, name string, _ []byte) (string, error) {
			uploads++
			if uploads == 1 {
				return "", context.DeadlineExceeded
			}
			return session.AttachmentPath(name), nil
		})
		w := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source, Attachments: upload}), server)
		failed := post{ID: "failed", ChannelID: "room", UserID: "new-owner", CreateAt: 2, Message: "failed input", FileIDs: []string{"file"}}
		next := post{ID: "next", ChannelID: "room", UserID: "new-owner", CreateAt: 3, Message: "next input"}
		w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v4/channels/room":
				return receiptResponse(t, channel{ID: "room", Type: "P"}), nil
			case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
				return receiptResponse(t, nil), nil
			case "/api/v4/channels/room/posts":
				return receiptResponse(t, receiptPage(failed, next)), nil
			case "/api/v4/posts/failed":
				return receiptResponse(t, failed), nil
			case "/api/v4/posts/next":
				return receiptResponse(t, next), nil
			case "/api/v4/files/file/info":
				size := int64(4)
				return receiptResponse(t, fileInfo{ID: "file", PostID: failed.ID, ChannelID: "room", Name: "notes.txt", Size: &size}), nil
			case "/api/v4/files/file":
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("file"))}, nil
			case "/api/v4/posts":
				var notice post
				if err := json.NewDecoder(req.Body).Decode(&notice); err != nil {
					return nil, err
				}
				notices++
				position, err := links.MattermostInputPosition(req.Context(), link, "generation")
				if err != nil || position == nil || position.PostID != failed.ID {
					t.Errorf("notice preceded input settlement: cursor=%+v, err=%v", position, err)
				}
				if notice.Message != inputPreparationTimeoutNotice {
					t.Errorf("unexpected preparation notice: %q", notice.Message)
				}
				return nil, errors.New("notice accepted but acknowledgment lost")
			}
			return nil, errors.New("unexpected request")
		})
		r := w.room(link.ChannelID)
		w.readChannelInput(r, post{}, links)
		if failFirstAdvance {
			position, err := links.MattermostInputPosition(t.Context(), link, "generation")
			if err != nil || position == nil || position.PostID != "anchor" || notices != 0 || uploads != 1 || len(source.input) != 0 {
				t.Fatalf("failed CAS: cursor=%+v notices=%d uploads=%d inputs=%d err=%v", position, notices, uploads, len(source.input), err)
			}
		}
		w.readChannelInput(r, post{}, links)
		wantNotices, wantUploads, wantInputs := 1, 1, 1
		if failFirstAdvance {
			wantNotices, wantUploads, wantInputs = 0, 2, 2
		}
		position, err := links.MattermostInputPosition(t.Context(), link, "generation")
		if err != nil || position == nil || position.PostID != next.ID || notices != wantNotices || uploads != wantUploads || len(source.input) != wantInputs {
			t.Fatalf("cursor=%+v notices=%d uploads=%d inputs=%d err=%v", position, notices, uploads, len(source.input), err)
		}
		if failFirstAdvance {
			input := <-source.input
			if input.Text != failed.Message || input.IdempotencyKey != w.key("message", failed.ID) ||
				!slices.Equal(input.Attachments, []string{attachmentName("file", "notes.txt")}) {
				t.Fatalf("input did not recover after the failed CAS: %+v", input)
			}
		}
		if input := <-source.input; input.Text != next.Message {
			t.Fatalf("input already refused was delivered: %+v", input)
		}
	})
}

func TestMattermostInputCatchupCompletesTimestampTieAcrossPages(t *testing.T) {
	mm := &historyMattermost{readback: make(map[string]post)}
	server := httptest.NewServer(mm)
	defer server.Close()
	link := Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"}
	links := &historyLinks{replayLinkStore: replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}},
		input: &InputPosition{CreateAt: 1, PostID: "anchor", After: "anchor"}}
	source := historyConversation{inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 4)},
		current: conversation.Conversation{ID: link.ConversationID, Status: conversation.StatusActive}}
	worker := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source}), server.URL)
	mm.put(post{ID: "anchor", ChannelID: "room", UserID: "new-bot", CreateAt: 1})
	mm.put(post{ID: "first", ChannelID: "room", UserID: "new-owner", Message: "first", CreateAt: 2})
	for i := range channelInputPage - 2 {
		mm.put(post{ID: "bot-" + strconv.Itoa(i), ChannelID: "room", UserID: "new-bot", CreateAt: int64(i + 3)})
	}
	for _, id := range []string{"tie-b", "tie-a"} {
		mm.put(post{ID: id, ChannelID: "room", UserID: "new-owner", Message: id, CreateAt: channelInputPage + 1})
	}
	worker.wakeInput(worker.room("room"), link)
	for _, want := range []string{"first", "tie-a", "tie-b"} {
		if got := inboundReceive(t, source.input); got.Text != want {
			t.Fatalf("got %q, want %q", got.Text, want)
		}
	}
	if pos := waitInputPosition(t, links, "tie-b"); pos.After != "bot-"+strconv.Itoa(channelInputPage-3) || len(source.input) != 0 {
		t.Fatalf("tie lost its preceding anchor or repeated input: %+v", pos)
	}
}

func waitInputPosition(t *testing.T, links *historyLinks, id string) InputPosition {
	t.Helper()
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		links.mu.Lock()
		link, generation := links.link, links.cursor.Generation
		links.mu.Unlock()
		position, err := links.MattermostInputPosition(t.Context(), link, generation)
		if err != nil {
			t.Fatal(err)
		}
		if position != nil && position.PostID == id {
			return *position
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("position did not settle through %s", id)
	return InputPosition{}
}

func TestMattermostInputCatchupAcrossReconnectAndRestart(t *testing.T) {
	mm := &historyMattermost{readback: make(map[string]post)}
	server := httptest.NewServer(mm)
	defer server.Close()
	links := &historyLinks{replayLinkStore: replayLinkStore{
		link:   Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"},
		cursor: delivery.Checkpoint{Generation: "generation", Seeded: true},
	}}
	source := historyConversation{
		inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 10)},
		current:              conversation.Conversation{ID: links.link.ConversationID, CreatedAt: time.UnixMilli(5), Status: conversation.StatusActive},
	}
	service := New(Dependencies{Links: links, Conversations: source})
	worker := connectMembershipTestWorker(t, service, server.URL)
	write := func(id, text string, at int64) {
		mm.put(post{ID: id, ChannelID: "room", UserID: "new-owner", CreateAt: at, Message: text})
	}
	write("anchor", "pre-existing channel use", 10)
	worker.discover()
	waitInputPosition(t, links, "anchor")
	if len(source.input) != 0 {
		t.Fatal("activation replayed old channel posts")
	}

	// No socket wake during the gap. Hello runs the same discover path.
	write("b", "second", 12)
	write("a", "first", 12)
	worker.discover()
	if a, b := inboundReceive(t, source.input), inboundReceive(t, source.input); a.Text != "first" || b.Text != "second" {
		t.Fatalf("same-timestamp recovery = %+v, %+v", a, b)
	}
	if position := waitInputPosition(t, links, "b"); position.After != "anchor" {
		t.Fatalf("lost the read anchor of the tie: %+v", position)
	}

	worker.cancel()
	worker.tasks.Wait()
	write("c", "original", 12) // another post with exactly the saved timestamp
	write("d", "deleted", 13)
	mm.mu.Lock()
	edited, deleted := mm.readback["c"], mm.readback["d"]
	edited.Message, deleted.DeleteAt = "edited", 14
	mm.readback["c"], mm.readback["d"] = edited, deleted
	mm.mu.Unlock()
	worker = connectMembershipTestWorker(t, service, server.URL)
	worker.discover()
	result := inboundReceive(t, source.input)
	if result.Text != "edited" || result.IdempotencyKey != worker.key("message", "c") {
		t.Fatalf("restarted input did not read the edit: %+v", result)
	}
	waitInputPosition(t, links, "d")
	if len(source.input) != 0 {
		t.Fatal("restart repeated settled input or sent a deleted post")
	}
}

func TestMattermostCatchupCancelCannotTargetANewerTurn(t *testing.T) {
	mm := &historyMattermost{readback: make(map[string]post)}
	server := httptest.NewServer(mm)
	defer server.Close()
	mm.put(post{ID: "anchor", ChannelID: "room", UserID: "new-bot", CreateAt: 10})
	mm.put(post{ID: "old-cancel", ChannelID: "room", UserID: "new-owner", CreateAt: 20, Message: "/Cancel"})
	links := &historyLinks{replayLinkStore: replayLinkStore{
		link:   Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"},
		cursor: delivery.Checkpoint{Generation: "generation", Seeded: true},
	}, input: &InputPosition{CreateAt: 10, PostID: "anchor", After: "anchor"}}
	newer := time.UnixMilli(30)
	source := historyConversation{
		inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 1)},
		cancels:              make(chan conversation.OperationRequestInput, 1),
		current: conversation.Conversation{ID: links.link.ConversationID, CreatedAt: time.UnixMilli(5), Status: conversation.StatusActive,
			Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentWorking,
				TurnID: "newer-turn", TurnStartedAt: &newer}}},
	}
	worker := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source}), server.URL)
	worker.discover()
	waitInputPosition(t, links, "old-cancel")
	if len(source.cancels) != 0 || len(source.input) != 0 {
		t.Fatal("old cancel reached the newer turn or was sent as input")
	}

	live := post{ID: "live-cancel", ChannelID: "room", UserID: "new-owner", CreateAt: 40, Message: "cancel"}
	mm.put(live)
	worker.enqueuePost(live)
	select {
	case request := <-source.cancels:
		if request.ExpectedTurnID != "newer-turn" || request.IdempotencyKey != worker.key("cancel", live.ID) {
			t.Fatalf("live cancel was not pinned to its post and turn: %+v", request)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("live cancel never reached its confirmed turn")
	}
	waitInputPosition(t, links, live.ID)
	if len(source.cancels) != 0 {
		t.Fatal("the live and catch-up paths canceled twice")
	}
}

func TestMattermostDurableInputRoutesDuringPauseWithoutAReader(t *testing.T) {
	mm := &historyMattermost{readback: make(map[string]post)}
	server := httptest.NewServer(mm)
	defer server.Close()
	const generation = "generation"
	link := Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: "room-conversation"}
	links := &historyLinks{replayLinkStore: replayLinkStore{
		link: link, cursor: delivery.Checkpoint{Generation: generation, Seeded: true},
	}, input: &InputPosition{CreateAt: 1, PostID: "anchor", After: "anchor"}}
	source := historyConversation{
		inboundConversations: inboundConversations{input: make(chan conversation.SendRequest, 2)},
		current: conversation.Conversation{ID: link.ConversationID, Status: conversation.StatusActive,
			Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}}},
	}
	worker := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source}), server.URL)
	room := worker.room(link.ChannelID)
	recovery := worker.recoveryFor(link, generation, worker.boundUser())
	recovery.beginAccessPause(1, outputAccessDenied)
	room.outputRecovery.Store(recovery)

	mm.put(post{ID: "anchor", ChannelID: "room", UserID: "new-bot", CreateAt: 1})
	mm.put(post{ID: "root", ChannelID: "room", UserID: "new-bot", CreateAt: 2, Props: map[string]any{
		threadConversationProp: link.ConversationID, threadGenerationProp: generation, threadRoleProp: string(conversation.Peer),
	}})
	mm.put(post{ID: "stale-root", ChannelID: "room", UserID: "new-bot", CreateAt: 3, Props: map[string]any{
		threadConversationProp: link.ConversationID, threadGenerationProp: "old-generation", threadRoleProp: string(conversation.Peer),
	}})
	mm.put(post{ID: "owner-reply", ChannelID: "room", UserID: "new-owner", RootID: "root", CreateAt: 4, Message: "continue"})
	mm.put(post{ID: "stale-reply", ChannelID: "room", UserID: "new-owner", RootID: "stale-root", CreateAt: 5, Message: "stale"})
	mm.put(post{ID: "foreign-reply", ChannelID: "room", UserID: "foreign", RootID: "root", CreateAt: 6, Message: "foreign"})
	worker.wakeInput(room, link)

	if got := inboundReceive(t, source.input); got.To != conversation.Peer || got.Text != "continue" ||
		got.IdempotencyKey != worker.key("message", "owner-reply") {
		t.Fatalf("durable input during pause: %+v", got)
	}
	waitInputPosition(t, links, "foreign-reply")
	checkpoint, err := links.MattermostCheckpoint(t.Context(), link)
	if err != nil || checkpoint.Seq != 0 || room.output.Reader != nil || !worker.outputPaused(link) || len(source.input) != 0 {
		t.Fatalf("input changed the output reader or sent an unauthorized reply: %+v, %v", checkpoint, err)
	}
}

func TestMattermostEmptyChannelCommandGetsFreshBudget(t *testing.T) {
	for _, command := range []string{"new", "connect"} {
		t.Run(command, func(t *testing.T) {
			f, original, _ := newRoomSettingsFixture(t, false)
			synctest.Test(t, func(t *testing.T) {
				w := connectMembershipTestWorker(t, original.service, original.config.ServerURL)
				w.config.PublicURL = original.config.PublicURL
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					if err := req.Context().Err(); err != nil {
						return nil, err
					}
					response := httptest.NewRecorder()
					f.ServeHTTP(response, req)
					return response.Result(), nil
				})
				r := w.room("channel")
				store := &linkAfterEmptyRead{newAfterCloseLinks: &newAfterCloseLinks{mattermostConnections: mattermostConnections{createdRoomLinks: &createdRoomLinks{}}}}
				w.service.deps.Links = store
				w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
				// A mutex wait cannot advance synctest time. Simulate the
				// previous action holding the lock between lookup and routing.
				r.mu.Lock()
				store.install = func() {
					time.Sleep(inboundTimeout + time.Second)
					r.mu.Unlock()
				}
				event := post{ID: "input", ChannelID: r.id, UserID: w.boundUser(), Message: command}
				w.readChannelInput(r, event, store)
				if command == "new" && r.wizard == nil || command == "connect" && !strings.Contains(strings.Join(f.messages(), " "), "No running sandboxes") {
					t.Fatalf("lost %s after waiting for the room: %q", command, f.messages())
				}
			})
		})
	}
}
