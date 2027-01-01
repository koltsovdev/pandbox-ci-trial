package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

func newFileReplayWorker(t *testing.T, server *httptest.Server, readErr error) (*worker, *roomInputConversations, *replayLinkStore) {
	t.Helper()
	source := &roomInputConversations{
		restartConversations: &restartConversations{
			wake: make(chan struct{}),
			current: conversation.Conversation{ID: "room-conversation", SessionID: "workspace", Status: conversation.StatusActive,
				Participants: []conversation.Participant{{Role: conversation.Primary}}},
		},
		input: make(chan conversation.SendRequest, 1),
	}
	store := &replayLinkStore{link: Link{ChannelID: "room", ConversationID: source.current.ID},
		cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	service := New(Dependencies{Links: store, Conversations: source,
		Exports: exportReaderFunc(func(context.Context, string, conversation.FileExportRef, int64) ([]byte, error) {
			if readErr != nil {
				return nil, readErr
			}
			return []byte("data"), nil
		}),
	})
	var w *worker
	if server == nil {
		// The caller supplies its own RoundTripper.
		w = connectMembershipTestWorker(t, service, "https://mattermost.invalid")
	} else {
		w = connectMembershipTestServer(t, service, server)
	}
	store.link.Instance = w.server
	event := fileExportFixture()
	event.Seq = 1
	event.ConversationID = source.current.ID
	event.FileExport.Instance = w.scope.ID
	event.FileExport.ChannelID = store.link.ChannelID
	source.events = []conversation.Event{event}
	source.publish(2, "The next agent reply")
	return w, source, store
}

func TestMattermostMalformedFileReceiptDoesNotParkDelivery(t *testing.T) {
	for _, fileIDs := range [][]string{nil, {"first", "second"}} {
		t.Run(fmt.Sprintf("%d file IDs", len(fileIDs)), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, source, store := newFileReplayWorker(t, nil, nil)
				w.outputPacer = delivery.NewPacer(0, nil)
				key := deliveryWriteKey{link: store.link, generation: store.cursor.Generation, botID: w.config.BotID,
					seq: 1, kind: "event", part: "create/"}
				malformed := markDeliveryPost(post{ID: "bad-post", ChannelID: "room", UserID: w.config.BotID,
					FileIDs: fileIDs}, key.marker())
				reads, uploads := 0, 0
				var sent []post
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/config/client":
						return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
					case "/api/v4/channels/room":
						return receiptResponse(t, channel{ID: "room", Type: "P"}), nil
					case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
						return receiptResponse(t, nil), nil
					case "/api/v4/channels/room/posts":
						reads++
						return receiptResponse(t, receiptPage(malformed)), nil
					case "/api/v4/files":
						uploads++
						return receiptResponse(t, map[string][]fileInfo{"file_infos": {{ID: "new-file", ChannelID: "room"}}}), nil
					case "/api/v4/files/new-file/info":
						return receiptResponse(t, fileInfo{ID: "new-file", PostID: "new-post", ChannelID: "room"}), nil
					case "/api/v4/posts":
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							return nil, err
						}
						p.ID = "new-post"
						sent = append(sent, p)
						if len(p.FileIDs) == 0 {
							source.mu.Lock()
							source.current.Status = conversation.StatusStopped
							source.mu.Unlock()
						}
						return receiptResponse(t, p), nil
					default:
						t.Errorf("unexpected receipt request: %s %s", req.Method, req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				r := w.room(store.link.ChannelID)
				if err := w.resumeReader(ctx, r, store.link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				select {
				case <-r.output.Reader.Done:
				case <-ctx.Done():
					t.Fatal("malformed file receipt parked the cursor")
				}
				checkpoint, err := store.MattermostCheckpoint(t.Context(), store.link)
				if err != nil || checkpoint.Seq != 2 || reads != 2 || uploads != 1 || len(sent) != 2 ||
					sent[0].Props[possibleDuplicateProp] != true || len(sent[0].FileIDs) != 1 || sent[0].FileIDs[0] != "new-file" ||
					sent[1].Message != "The next agent reply" || sent[1].Props[possibleDuplicateProp] != nil {
					t.Fatalf("checkpoint=%+v reads=%d uploads=%d posts=%+v err=%v", checkpoint, reads, uploads, sent, err)
				}
			})
		})
	}
}

func TestMattermostFileWaitKeepsInboundAvailable(t *testing.T) {
	synctest.Test(t, checkMattermostFileWaitKeepsInboundAvailable)
}

func checkMattermostFileWaitKeepsInboundAvailable(t *testing.T) {
	ownerPost := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "Work while the file is pending"}
	server, posts := roomInputTestServer(t, ownerPost)
	w, source, store := newFileReplayWorker(t, server, session.ErrInvalidInput)
	r := w.room(store.link.ChannelID)
	if err := w.resumeReader(t.Context(), r, store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	select {
	case waiting := <-posts:
		if !strings.Contains(waiting.Message, "waiting to deliver a workspace file") || !strings.Contains(waiting.Message, "You can still send messages") ||
			strings.Contains(waiting.Message, "report.txt") || len(waiting.FileIDs) != 0 || waiting.ChannelID != r.id {
			t.Fatalf("unexpected waiting notice %+v", waiting)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("file wait did not publish a notice")
	}

	w.onPost(r, ownerPost)
	input := inboundReceive(t, source.input)
	if input.Text != "Work while the file is pending" || input.ConversationID != store.link.ConversationID || input.To != conversation.Primary {
		t.Fatalf("inbound during wait = %+v", input)
	}
	checkpoint, err := store.MattermostCheckpoint(t.Context(), store.link)
	if err != nil || checkpoint.Seq != 0 || w.outputPaused(store.link) || len(posts) != 0 {
		t.Fatalf("file wait checkpoint=%+v err=%v paused=%v extra posts=%d", checkpoint, err, w.outputPaused(store.link), len(posts))
	}
}

func TestMattermostFileReplaySettlesOnlyAcknowledgedRefusal(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			posts := make(chan post, 4)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				reply := json.NewEncoder(out)
				switch req.URL.Path {
				case "/api/v4/channels/direct":
					out.WriteHeader(http.StatusServiceUnavailable)
				case "/api/v4/channels/room/posts":
					_ = reply.Encode(receiptPage())
				case "/api/v4/config/client":
					_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
				case "/api/v4/channels/room":
					_ = reply.Encode(channel{ID: "room", Type: "P"})
				case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
					out.WriteHeader(http.StatusOK)
				case "/api/v4/posts":
					var sent post
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
						t.Errorf("post decode: %v", err)
					}
					posts <- sent
					if strings.Contains(sent.Message, "no longer available for delivery") {
						out.WriteHeader(status)
					}
					sent.ID = "posted"
					_ = reply.Encode(sent)
				default:
					t.Errorf("unreadable workspace file triggered unexpected operation %s %s", req.Method, req.URL.Path)
					http.NotFound(out, req)
				}
			}))
			defer server.Close()
			// The bridge maps chmod 000 to a changed file, and the conversation
			// service exposes that confirmed loss as ErrChatFileGone.
			w, source, store := newFileReplayWorker(t, server, conversation.ErrChatFileGone)
			r := w.room(store.link.ChannelID)
			if err := w.resumeReader(t.Context(), r, store.link); err != nil {
				t.Fatal(err)
			}
			defer r.output.Stop()
			first := inboundReceive(t, posts)
			if !strings.Contains(first.Message, "no longer available for delivery") || len(first.FileIDs) != 0 || first.ChannelID != r.id {
				t.Fatalf("file refusal = %+v", first)
			}
			want := uint64(0)
			if status == http.StatusCreated {
				if next := inboundReceive(t, posts); next.Message != "The next agent reply" {
					t.Fatalf("next output = %+v", next)
				}
				source.mu.Lock()
				source.current.Status = conversation.StatusStopped
				close(source.wake)
				source.wake = make(chan struct{})
				source.mu.Unlock()
				want = 2
			}
			if status == http.StatusForbidden {
				waitUntilOutputPaused(t, w, store.link)
			} else {
				_ = inboundReceive(t, r.output.Reader.Done)
			}
			checkpoint, err := store.MattermostCheckpoint(t.Context(), store.link)
			if err != nil || checkpoint.Seq != want || w.outputPaused(store.link) != (status == http.StatusForbidden) {
				t.Fatalf("checkpoint=%+v err=%v paused=%v want=%d", checkpoint, err, w.outputPaused(store.link), want)
			}
			for len(posts) != 0 {
				if extra := <-posts; extra.Message == first.Message || extra.Message == "The next agent reply" {
					t.Fatalf("unconfirmed notice released or repeated file output: %+v", extra)
				}
			}
		})
	}
}

func TestMattermostUploadStatusKeepsCursorUnlessPayloadRefusalIsConfirmed(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
		paused  bool
		uploads int32
	}{
		{http.StatusUnauthorized, "", true, 1},
		{http.StatusBadRequest, "waiting to deliver a workspace file", false, 3},
		{http.StatusForbidden, "waiting to deliver a workspace file", false, 3},
		{http.StatusRequestTimeout, "waiting to deliver a workspace file", false, 3},
		{http.StatusServiceUnavailable, "waiting to deliver a workspace file", false, 3},
		{http.StatusRequestEntityTooLarge, "exceeds its size limit", false, 1},
	} {
		check := func(t *testing.T) {
			posts := make(chan post, 8)
			var uploads atomic.Int32
			ownerPost := post{ID: "during-upload-hold", ChannelID: "room", UserID: "new-owner", Message: "Work while uploads wait"}
			server := pipeServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				reply := json.NewEncoder(out)
				switch req.URL.Path {
				case "/api/v4/channels/room/posts":
					_ = reply.Encode(receiptPage())
				case "/api/v4/config/client":
					_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
				case "/api/v4/channels/room":
					_ = reply.Encode(channel{ID: "room", Type: "P"})
				case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner",
					"/api/v4/posts/confirmed-text-post/patch":
					out.WriteHeader(http.StatusOK)
				case "/api/v4/posts/" + ownerPost.ID:
					_ = reply.Encode(ownerPost)
				case "/api/v4/files":
					uploads.Add(1)
					out.WriteHeader(tc.status)
				case "/api/v4/posts":
					var sent post
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
						t.Errorf("post decode: %v", err)
					}
					if sent.Message != "Pandbox" || sent.PendingPostID != "" {
						posts <- sent
					}
					sent.ID = "confirmed-text-post"
					_ = reply.Encode(sent)
				default:
					t.Errorf("unexpected operation %s %s", req.Method, req.URL.Path)
					http.NotFound(out, req)
				}
			}))
			defer server.Close()
			w, source, store := newFileReplayWorker(t, server, nil)
			r := w.room(store.link.ChannelID)
			if err := w.resumeReader(t.Context(), r, store.link); err != nil {
				t.Fatal(err)
			}
			defer r.output.Stop()

			if tc.message != "" {
				select {
				case notice := <-posts:
					if !strings.Contains(notice.Message, tc.message) || len(notice.FileIDs) != 0 {
						t.Fatalf("upload %d produced %+v, want notice containing %q", tc.status, notice, tc.message)
					}
				case <-time.After(8 * time.Second):
					t.Fatal("did not receive a notice after the upload failure")
				}
			}

			want := uint64(0)
			switch tc.status {
			case http.StatusRequestEntityTooLarge:
				if next := inboundReceive(t, posts); next.Message != "The next agent reply" {
					t.Fatalf("next event = %+v", next)
				}
				source.mu.Lock()
				source.current.Status = conversation.StatusStopped
				close(source.wake)
				source.wake = make(chan struct{})
				source.mu.Unlock()
				_ = inboundReceive(t, r.output.Reader.Done)
				want = 2
			case http.StatusUnauthorized:
				waitUntilOutputPaused(t, w, store.link)
			default:
				w.onPost(r, ownerPost)
				if input := inboundReceive(t, source.input); input.Text != "Work while uploads wait" || input.To != conversation.Primary {
					t.Fatalf("temporary upload refusal prevented inbound delivery: %+v", input)
				}
			}
			cursor, err := store.MattermostCheckpoint(t.Context(), store.link)
			if err != nil || cursor.Seq != want || w.outputPaused(store.link) != tc.paused || uploads.Load() != tc.uploads || len(posts) != 0 {
				t.Fatalf("checkpoint=%+v err=%v paused=%v uploads=%d extra posts=%d", cursor, err, w.outputPaused(store.link), uploads.Load(), len(posts))
			}
		}
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, check)
		})
	}
}

func TestMattermostReplayUsesRaisedFileLimit(t *testing.T) {
	var limit atomic.Int64
	limit.Store(2)
	posts := make(chan post, 2)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/room/posts":
			_ = reply.Encode(receiptPage())
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383", "MaxFileSize": fmt.Sprint(limit.Load())})
		case "/api/v4/channels/room":
			_ = reply.Encode(channel{ID: "room", Type: "P"})
		case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner":
			out.WriteHeader(http.StatusOK)
		case "/api/v4/files":
			if limit.Load() < int64(len("data")) || req.FormValue("channel_id") != "room" {
				out.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			_ = reply.Encode(map[string]any{"file_infos": []fileInfo{{ID: "report", ChannelID: "room"}}})
		case "/api/v4/posts":
			var sent post
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Errorf("post decode: %v", err)
			}
			posts <- sent
			sent.ID = "posted"
			_ = reply.Encode(sent)
		case "/api/v4/files/report/info":
			_ = reply.Encode(fileInfo{ID: "report", ChannelID: "room", PostID: "posted"})
		default:
			t.Errorf("unexpected operation %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	w, source, store := newFileReplayWorker(t, server, nil)
	file := source.events[0]
	source.current.EventSeq = 0
	source.events = nil
	r := w.room(store.link.ChannelID)
	if err := w.resumeReader(t.Context(), r, store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()

	// Let the reader finish using its initial client configuration before
	// the provider raises its limit and the newly admissible file appears.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		source.mu.Lock()
		started := len(source.reads) != 0
		if started {
			limit.Store(16)
			source.events = append(source.events, file)
			source.current.EventSeq = file.Seq
			close(source.wake)
			source.wake = make(chan struct{})
		}
		source.mu.Unlock()
		if started {
			break
		}
		if !wait(ctx, 10*time.Millisecond) {
			t.Fatal("reader did not start with its initial configuration")
		}
	}
	if sent := inboundReceive(t, posts); len(sent.FileIDs) != 1 || sent.FileIDs[0] != "report" {
		t.Fatalf("raised limit produced %+v instead of the attachment", sent)
	}
	for {
		cursor, err := store.MattermostCheckpoint(ctx, store.link)
		if err != nil {
			t.Fatal(err)
		}
		if cursor.Seq == file.Seq {
			break
		}
		if !wait(ctx, 10*time.Millisecond) {
			t.Fatal("the attachment was not confirmed at its checkpoint")
		}
	}
}

func waitUntilOutputPaused(t *testing.T, w *worker, link Link) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for !w.outputPaused(link) {
		if !wait(ctx, 5*time.Millisecond) {
			t.Fatal("output did not enter the access pause")
		}
	}
}
