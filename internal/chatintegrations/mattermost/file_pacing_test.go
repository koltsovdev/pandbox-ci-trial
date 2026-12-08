package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type fileTestTransport func(*http.Request) (*http.Response, error)

func (f fileTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestMattermostSlowFileReadsLeaveTimeForSafeTextPostRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowRead = 10 * time.Second
		const textRoom = "text-room"
		startFiles := make(chan struct{})
		var textPosts []post
		client := newClient("https://mattermost.invalid", "fixture")
		client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
			var reply any
			switch req.URL.Path {
			case "/api/v4/posts":
				var sent post
				if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
					return nil, err
				}
				if sent.ChannelID == textRoom {
					textPosts = append(textPosts, sent)
					if len(textPosts) == 1 {
						close(startFiles)
						// Mattermost may have created the post before the
						// client lost its response.
						return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("{"))}, nil
					}
				}
				sent.ID = "post-" + sent.ChannelID
				reply = sent
			case "/api/v4/files":
				channelID := req.FormValue("channel_id")
				reply = map[string]any{"file_infos": []fileInfo{{ID: "file-" + channelID, ChannelID: channelID}}}
			default:
				channelID := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/api/v4/files/file-"), "/info")
				reply = fileInfo{ID: "file-" + channelID, ChannelID: channelID, PostID: "post-" + channelID}
			}
			body, err := json.Marshal(reply)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
		})
		exports := exportReaderFunc(func(ctx context.Context, _ string, _ conversation.FileExportRef, _ int64) ([]byte, error) {
			if !wait(ctx, slowRead) {
				return nil, ctx.Err()
			}
			return []byte("data"), nil
		})
		w := &worker{owner: "owner", client: client, service: New(Dependencies{Exports: exports}),
			scope: chatintegrations.Instance{ID: "instance"}}
		pacer := delivery.NewPacer(mattermostPostInterval, nil)
		results := make(chan delivery.Result, 3)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for index := range cap(results) {
			go func() {
				select {
				case <-ctx.Done():
					return
				case <-startFiles:
				}
				channelID := "file-room-" + strconv.Itoa(index)
				sender := testEventSender(w, channelID)
				sender.pacer, sender.generation = pacer, "generation"
				event := fileExportFixture()
				event.FileExport.ChannelID = channelID
				room := conversation.Conversation{SessionID: "workspace", Participants: []conversation.Participant{{Role: conversation.Primary}}}
				results <- sender.SendEvent(ctx, room, event)
			}()
		}

		text := testEventSender(w, textRoom)
		text.pacer = pacer
		start := time.Now()
		result := text.create(ctx, post{Message: "A text reply"})
		elapsed := time.Since(start)
		if result.outcome != deliveryConfirmed || elapsed >= slowRead || len(textPosts) != 2 ||
			textPosts[0].PendingPostID == "" || textPosts[0].PendingPostID != textPosts[1].PendingPostID {
			t.Fatalf("text retry got result=%+v, elapsed=%s, posts=%v", result, elapsed, textPosts)
		}
		for range cap(results) {
			if file := <-results; file.Outcome != delivery.Delivered {
				t.Fatalf("prepared upload did not deliver: %+v", file)
			}
		}
	})
}

func TestMattermostFileRechecksStopAndLinkAfterWaitingForDispatch(t *testing.T) {
	for _, phase := range []string{"upload", "attach"} {
		for _, change := range []string{"stop", "relink"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkFileRevocationWhileQueued(t, phase, change)
				})
			})
		}
	}
}

func checkFileRevocationWhileQueued(t *testing.T, phase, change string) {
	t.Helper()
	const interval = time.Second
	const roomID, channelID = "conversation", "file-room"
	const address = "https://mattermost.invalid"
	source := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
		ID: roomID, SessionID: "workspace", Status: conversation.StatusActive, EventSeq: 1,
		Participants: []conversation.Participant{{Role: conversation.Primary}},
	}}
	store := &replayLinkStore{link: Link{Instance: linkScope(address), ChannelID: channelID, ConversationID: roomID},
		cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	cursor := store.cursor
	prepared := false
	exports := exportReaderFunc(func(context.Context, string, conversation.FileExportRef, int64) ([]byte, error) {
		prepared = true
		return []byte("data"), nil
	})
	w := connectMembershipTestWorker(t, New(Dependencies{Conversations: source, Links: store, Exports: exports}), address)
	uploads, posts := 0, 0
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		var body any
		switch req.URL.Path {
		case "/api/v4/files":
			uploads++
			body = map[string]any{"file_infos": []fileInfo{{ID: "file", ChannelID: channelID}}}
		case "/api/v4/posts":
			posts++
			body = post{ID: "post", ChannelID: channelID}
		case "/api/v4/files/file/info":
			body = fileInfo{ID: "file", ChannelID: channelID, PostID: "post"}
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
		encoded, err := json.Marshal(body)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(encoded))}, err
	})
	event := fileExportFixture()
	event.Seq, event.ConversationID = 1, roomID
	event.FileExport.Instance, event.FileExport.ChannelID = w.scope.ID, channelID
	source.events = []conversation.Event{event}

	checkpoints := roomCheckpoints{store: store, link: store.link}
	auth := outputAuthority{worker: w, checkpoints: checkpoints, generation: cursor.Generation,
		owner: w.boundUser()}
	auth.verifiedTo.Store(time.Now().Add(time.Minute).UnixNano())
	pacer := delivery.NewPacer(interval, nil)
	sender := testEventSender(w, channelID)
	sender.pacer, sender.generation = pacer, cursor.Generation
	sender.checkFileRoom, sender.checkFileLink = w.fileRoomCheck(roomID), auth.checkIdentity
	checked := make(chan struct{})
	validated := false
	allow := func(context.Context) error { return nil }
	sender.checkLink = func(ctx context.Context) error {
		if err := auth.check(ctx); err != nil {
			return err
		}
		atTargetPhase := (phase == "upload" && prepared) || (phase == "attach" && uploads == 1)
		if !validated && atTargetPhase {
			// A competing write claims the next interval after this file's
			// preflight check. The file has to queue before it can dispatch.
			if err := pacer.Attempt(ctx, allow, allow); err != nil {
				return err
			}
			validated = true
			close(checked)
		}
		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	reader := w.deliveryReader(checkpoints)
	reader.Sink = &sender
	go func() { done <- reader.Run(ctx, cursor) }()
	select {
	case <-checked:
	case <-done:
		t.Fatal("file reader ended before the queued dispatch")
	}
	synctest.Wait()
	switch change {
	case "stop":
		source.mu.Lock()
		source.current.StopStatus = conversation.StatusStopped
		source.mu.Unlock()
	case "relink":
		store.mu.Lock()
		store.cursor.Generation = "replaced"
		store.mu.Unlock()
	}
	time.Sleep(2 * interval)
	synctest.Wait()
	got, err := store.MattermostCheckpoint(ctx, store.link)
	wantUploads := 0
	wantSeq := uint64(0)
	if phase == "attach" {
		wantUploads = 1 // the upload was acknowledged before the attach queued
	} else if change == "stop" {
		wantSeq = event.Seq
	}
	if err != nil || got.Seq != wantSeq || uploads != wantUploads || posts != 0 {
		t.Fatalf("after %s during %s: checkpoint=%+v err=%v uploads=%d posts=%d, want seq=%d uploads=%d and no post",
			change, phase, got, err, uploads, posts, wantSeq, wantUploads)
	}
	cancel()
	<-done
}

type filePostAuthoritySource struct {
	*roomInputConversations
	authorize func(context.Context) error
}

func (s filePostAuthoritySource) ChatFileDeliveryOpen(ctx context.Context, owner, id string) (bool, error) {
	if err := s.authorize(ctx); err != nil {
		return false, err
	}
	return s.roomInputConversations.ChatFileDeliveryOpen(ctx, owner, id)
}

func TestMattermostAttachRetriesATemporaryDispatchCheckWithSameUpload(t *testing.T) {
	for _, loseFirstReply := range []bool{false, true} {
		t.Run(strconv.FormatBool(loseFirstReply), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkAttachAfterDispatchTimeout(t, loseFirstReply)
			})
		})
	}
}

func checkAttachAfterDispatchTimeout(t *testing.T, loseFirstReply bool) {
	t.Helper()
	const address = "https://mattermost.invalid"
	w, source, store := newFileReplayWorker(t, address, nil)
	source.events = source.events[:1]
	source.current.EventSeq = 1
	timedOut := make(chan struct{})
	attached := make(chan post, 1)
	uploads := 0
	var attempts []post
	timedOutOnce := false
	attemptsBeforeTimeout := 0
	if loseFirstReply {
		attemptsBeforeTimeout = 1
	}
	w.service.deps.Conversations = filePostAuthoritySource{source, func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !timedOutOnce && uploads == 1 && len(attempts) == attemptsBeforeTimeout && ok &&
			time.Until(deadline) <= fileDispatchCheckBudget {
			timedOutOnce = true
			<-ctx.Done()
			close(timedOut)
			return ctx.Err()
		}
		return nil
	}}
	w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		var reply any
		switch req.URL.Path {
		case "/api/v4/channels/room/posts":
			reply = receiptPage()
		case "/api/v4/config/client":
			reply = map[string]string{"MaxPostSize": "16383"}
		case "/api/v4/channels/room":
			reply = channel{ID: "room", Type: "P"}
		case "/api/v4/channels/room/members/new-bot", "/api/v4/channels/room/members/new-owner", "/api/v4/posts/control/patch":
			reply = struct{}{}
		case "/api/v4/files":
			uploads++
			reply = map[string]any{"file_infos": []fileInfo{{ID: "original-file", ChannelID: "room"}}}
		case "/api/v4/posts":
			var sent post
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				return nil, err
			}
			if len(sent.FileIDs) == 0 {
				reply = post{ID: "control", ChannelID: "room"}
				break
			}
			attempts = append(attempts, sent)
			if loseFirstReply && len(attempts) == 1 {
				return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader("{"))}, nil
			}
			attached <- sent
			reply = post{ID: "attachment-post", ChannelID: "room"}
		case "/api/v4/files/original-file/info":
			reply = fileInfo{ID: "original-file", ChannelID: "room", PostID: "attachment-post"}
		case "/api/v4/posts/input":
			reply = post{ID: "input", ChannelID: "room", UserID: "new-owner", Message: "Continue during the check"}
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
		body, err := json.Marshal(reply)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
	})
	r := w.room(store.link.ChannelID)
	if err := w.resumeReader(t.Context(), r, store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	select {
	case <-timedOut:
	case <-time.After(5 * time.Second):
		t.Fatal("attachment never reached its dispatch check")
	}
	synctest.Wait()
	cursor, err := store.MattermostCheckpoint(t.Context(), store.link)
	if err != nil || cursor.Seq != 0 || w.outputPaused(store.link) || uploads != 1 || len(attempts) != attemptsBeforeTimeout {
		t.Fatalf("during timeout: cursor=%+v err=%v paused=%v uploads=%d attachment attempts=%d",
			cursor, err, w.outputPaused(store.link), uploads, len(attempts))
	}
	w.onPost(r, post{ID: "input", ChannelID: r.id, UserID: "new-owner", Message: "Continue during the check"})
	if input := inboundReceive(t, source.input); input.Text != "Continue during the check" || input.To != conversation.Primary {
		t.Fatalf("inbound while attachment waits = %+v", input)
	}
	sent := inboundReceive(t, attached)
	synctest.Wait()
	cursor, err = store.MattermostCheckpoint(t.Context(), store.link)
	if err != nil || cursor.Seq != 1 || uploads != 1 || len(attempts) != attemptsBeforeTimeout+1 ||
		sent.PendingPostID == "" || sent.PendingPostID != attempts[0].PendingPostID ||
		len(sent.FileIDs) != 1 || sent.FileIDs[0] != "original-file" {
		t.Fatalf("after retry: cursor=%+v err=%v uploads=%d attempts=%+v", cursor, err, uploads, attempts)
	}
}
