package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

type fileDeliveryTestLog chan string

func (log fileDeliveryTestLog) Write(line []byte) (int, error) {
	select {
	case log <- string(line):
	default:
	}
	return len(line), nil
}

type exportReaderFunc func(context.Context, string, conversation.FileExportRef, int64) ([]byte, error)

func (f exportReaderFunc) ReadChatFileExport(ctx context.Context, owner string, ref conversation.FileExportRef, size int64) ([]byte, error) {
	return f(ctx, owner, ref, size)
}

func fileExportFixture() conversation.Event {
	return conversation.Event{Type: conversation.EventAgentFileExport, Seq: 9, Role: conversation.Primary,
		Data: map[string]any{"name": "report.txt", "size": int32(4)},
		FileExport: &conversation.FileExportRef{Provider: credentials.MattermostKind, Instance: "instance",
			ChannelID: "channel", LinkGeneration: "generation", SessionID: "workspace",
			RelativePath: "private/report.txt", RuntimeIncarnation: "incarnation", SHA256: "digest"}}
}

func TestMattermostFileDeliveryRequiresTheExactAssociation(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		mode                  string
		want                  delivery.Outcome
		permanent             bool
		uploads, posts, infos int
	}{
		{"confirmed", "", delivery.Delivered, false, 1, 1, 1},
		{"attachment delayed", "attach-lag", delivery.Delivered, false, 1, 1, 2},
		{"wrong post", "wrong-post", delivery.Unconfirmed, false, 1, 1, 1},
		{"wrong channel", "wrong-channel", delivery.Unconfirmed, false, 1, 1, 1},
		{"lost upload", "upload-lost", delivery.Deferred, false, 1, 0, 0},
		{"malformed upload acknowledgement", "upload-malformed", delivery.Deferred, false, 1, 0, 0},
		{"event exceeds the export ceiling", "event-over-limit", delivery.Refused, false, 0, 0, 0},
		{"upload too large", "status-413", delivery.Refused, true, 1, 1, 0},
		{"upload bad request", "status-400", delivery.Deferred, false, 1, 0, 0},
		{"upload unauthorized", "status-401", delivery.Refused, false, 1, 0, 0},
		{"upload forbidden", "status-403", delivery.Deferred, false, 1, 0, 0},
		{"upload timeout", "status-408", delivery.Deferred, false, 1, 0, 0},
		{"upload conflict", "status-409", delivery.Deferred, false, 1, 0, 0},
		{"upload endpoint unavailable", "status-404", delivery.Deferred, false, 1, 0, 0},
		{"uploads disabled", "disabled", delivery.Deferred, false, 0, 0, 0},
		{"uploads reenabled", "reenabled", delivery.Delivered, false, 1, 1, 1},
		{"upload rate limit", "upload-429", delivery.Delivered, false, 2, 1, 1},
		{"lost post", "post-lost", delivery.Delivered, false, 1, 2, 1},
		{"post rate limit", "post-429", delivery.Delivered, false, 1, 2, 1},
		{"vanished file", "gone", delivery.Refused, true, 0, 1, 0},
		{"temporary read failure", "read-error", delivery.Deferred, false, 0, 0, 0},
		{"sandbox recovering", "recovering", delivery.Deferred, false, 0, 0, 0},
		{"delivery slots full", "busy", delivery.Deferred, false, 0, 0, 0},
		{"authority lost during read retry", "lost-during-retry", delivery.Refused, false, 0, 0, 0},
		{"link replaced", "relinked", delivery.Skipped, false, 0, 0, 0},
		{"authority changed after read", "closed", delivery.Refused, false, 0, 0, 0},
		{"room stopped after read", "stop", delivery.Skipped, false, 0, 0, 0},
	} {
		t.Run(tc.name, withVirtualTime(func(t *testing.T) {
			var mu sync.Mutex
			uploads, posts, infos := 0, 0, 0
			var pendingID string
			server := pipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v4/config/client":
					_ = json.NewEncoder(w).Encode(map[string]string{"MaxPostSize": "1024", "EnableFileAttachments": strconv.FormatBool(tc.mode != "disabled")})
				case "POST /api/v4/files":
					uploads++
					if r.Header.Get("Authorization") != "Bearer fixture" || r.FormValue("channel_id") != "channel" {
						t.Error("upload was not scoped to the authenticated channel")
					}
					file, header, err := r.FormFile("files")
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					body, err := io.ReadAll(file)
					_ = file.Close()
					if err != nil || header.Filename != "report.txt" || string(body) != "data" {
						t.Errorf("uploaded %s %q, %v", header.Filename, body, err)
					}
					switch {
					case tc.mode == "upload-429" && uploads == 1:
						w.WriteHeader(http.StatusTooManyRequests)
					case strings.HasPrefix(tc.mode, "status-"):
						status, _ := strconv.Atoi(strings.TrimPrefix(tc.mode, "status-"))
						w.WriteHeader(status)
					case tc.mode == "upload-lost":
						w.WriteHeader(http.StatusServiceUnavailable)
					case tc.mode == "upload-malformed":
						_, _ = io.WriteString(w, "{")
					default:
						_ = json.NewEncoder(w).Encode(map[string]any{"file_infos": []fileInfo{{ID: "file", ChannelID: "channel"}}})
					}
				case "POST /api/v4/posts":
					posts++
					var sent post
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || sent.ChannelID != "channel" || sent.PendingPostID == "" {
						t.Errorf("post frame = %+v, %v", sent, err)
					}
					if strings.Contains(sent.Message, "private/") {
						t.Errorf("private path reached Mattermost: %s", sent.Message)
					}
					if tc.permanent {
						if len(sent.FileIDs) != 0 || !(strings.Contains(sent.Message, "size limit") || strings.Contains(sent.Message, "no longer available")) {
							t.Errorf("refusal notice = %+v", sent)
						}
					} else if !slices.Equal(sent.FileIDs, []string{"file"}) {
						t.Errorf("attachment IDs = %v", sent.FileIDs)
					}
					if pendingID != "" && sent.PendingPostID != pendingID {
						t.Error("retry changed pending_post_id")
					}
					pendingID = sent.PendingPostID
					if tc.mode == "post-429" && posts == 1 {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					if tc.mode == "post-lost" && posts == 1 {
						_, _ = io.WriteString(w, "{")
						return
					}
					_ = json.NewEncoder(w).Encode(post{ID: "post", ChannelID: "channel", FileIDs: sent.FileIDs})
				case "GET /api/v4/files/file/info":
					infos++
					info := fileInfo{ID: "file", ChannelID: "channel", PostID: "post"}
					switch {
					case tc.mode == "wrong-post":
						info.PostID = "different-post"
					case tc.mode == "wrong-channel":
						info.ChannelID = "different-channel"
					case tc.mode == "attach-lag" && infos == 1:
						info.PostID = ""
					}
					_ = json.NewEncoder(w).Encode(info)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			access := true
			reads := 0
			event := fileExportFixture()
			if tc.mode == "event-over-limit" {
				event.Data["size"] = int64(session.MaxUploadBytes + 1)
			}
			exports := exportReaderFunc(func(_ context.Context, owner string, ref conversation.FileExportRef, size int64) ([]byte, error) {
				reads++
				if owner != "owner" || ref != *event.FileExport || size != 4 {
					t.Errorf("replay source = %s %+v %d", owner, ref, size)
				}
				if tc.mode == "closed" || tc.mode == "stop" {
					access = false
				}
				if tc.mode == "gone" {
					return nil, conversation.ErrChatFileGone
				}
				switch tc.mode {
				case "lost-during-retry":
					access = false
					fallthrough
				case "read-error":
					return nil, errors.New("bridge unavailable")
				case "recovering":
					return nil, session.ErrInvalidInput
				}
				return []byte("data"), nil
			})
			w := &worker{service: New(Dependencies{Exports: exports}), owner: "owner", client: pipeClient(server, "fixture"),
				scope: chatintegrations.Instance{ID: "instance"}}
			if tc.mode == "busy" {
				for i := 0; i < maxConcurrentFileDeliveries; i++ {
					w.service.fileDeliveries <- struct{}{}
				}
			}
			sender := testEventSender(w, "channel")
			sender.generation = "generation"
			sender.filesDisabled = tc.mode == "disabled" || tc.mode == "reenabled"
			if tc.mode == "relinked" {
				sender.generation = "replacement"
			}
			if tc.mode == "stop" {
				sender.checkFileRoom = func(context.Context) error {
					if !access {
						return errFileRoomClosed
					}
					return nil
				}
			}
			sender.checkLink = func(context.Context) error {
				if !access {
					return errRoomAccessDenied
				}
				return nil
			}
			room := conversation.Conversation{SessionID: "workspace", Participants: []conversation.Participant{{Role: conversation.Primary}}}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			result := sender.SendEvent(ctx, room, event)
			if tc.mode == "lost-during-retry" {
				if result.Outcome != delivery.Deferred {
					t.Fatalf("first temporary failure = %+v", result)
				}
				result = sender.SendEvent(ctx, room, event)
			}
			if result.Outcome != tc.want || result.Permanent != tc.permanent {
				t.Fatalf("result %+v, want outcome %v permanent %v", result, tc.want, tc.permanent)
			}
			if tc.permanent {
				if notice := sender.SendRefusalNotice(ctx, room, event.Seq); notice.Outcome != delivery.Delivered {
					t.Fatalf("notice %+v", notice)
				}
			}
			switch tc.mode {
			case "read-error", "recovering":
				if reads != 1 {
					t.Fatalf("temporary failure took %d read attempts", reads)
				}
			case "busy", "disabled", "event-over-limit":
				if reads != 0 {
					t.Fatal("a file that could not be uploaded reached the reader")
				}
			case "upload-429":
				if reads != 2 {
					t.Fatalf("upload retry reused stale bytes after rate limiting")
				}
			case "post-429":
				if reads != 1 {
					t.Fatalf("post retry read the file again")
				}
			case "lost-during-retry":
				if reads != 1 {
					t.Fatalf("read retried after link authority was lost")
				}
			}
			if (tc.mode == "closed" || tc.mode == "lost-during-retry") && !errors.Is(result.Err, errRoomAccessDenied) {
				t.Fatalf("closed link error = %v", result.Err)
			}
			mu.Lock()
			defer mu.Unlock()
			if uploads != tc.uploads || posts != tc.posts || infos != tc.infos {
				t.Fatalf("upload/post/info = %d/%d/%d, want %d/%d/%d", uploads, posts, infos, tc.uploads, tc.posts, tc.infos)
			}
		}))
	}
}

func TestMattermostRetryAfterLeavesFileCapacityForAnotherRoom(t *testing.T) {
	for _, phase := range []string{"upload", "attach"} {
		t.Run(phase, func(t *testing.T) {
			attempts := make(chan string, maxConcurrentFileDeliveries)
			releaseResponses := make(chan struct{})
			const fast = "another-room"
			replyRateLimit := func(out http.ResponseWriter, req *http.Request, channel string) {
				attempts <- channel
				select {
				case <-releaseResponses:
					out.Header().Set("Retry-After", "60")
					out.WriteHeader(http.StatusTooManyRequests)
				case <-req.Context().Done():
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch {
				case req.Method == http.MethodPost && req.URL.Path == "/api/v4/files":
					channelID := req.FormValue("channel_id")
					if phase == "upload" && channelID != fast {
						replyRateLimit(out, req, channelID)
						return
					}
					_ = json.NewEncoder(out).Encode(map[string]any{"file_infos": []fileInfo{{ID: "file-" + channelID, ChannelID: channelID}}})
				case req.Method == http.MethodPost && req.URL.Path == "/api/v4/posts":
					var sent post
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || !slices.Equal(sent.FileIDs, []string{"file-" + sent.ChannelID}) {
						t.Errorf("attachment post = %+v, %v", sent, err)
					}
					if phase == "attach" && sent.ChannelID != fast {
						replyRateLimit(out, req, sent.ChannelID)
						return
					}
					sent.ID = "post-" + sent.ChannelID
					_ = json.NewEncoder(out).Encode(sent)
				case req.URL.Path == "/api/v4/files/file-"+fast+"/info":
					_ = json.NewEncoder(out).Encode(fileInfo{ID: "file-" + fast, ChannelID: fast, PostID: "post-" + fast})
				default:
					t.Errorf("unexpected REST request %s %s", req.Method, req.URL.Path)
					out.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			exports := exportReaderFunc(func(context.Context, string, conversation.FileExportRef, int64) ([]byte, error) {
				return []byte("data"), nil
			})
			w := &worker{owner: "owner", service: New(Dependencies{Exports: exports}),
				client: newClient(server.URL, "fixture"), scope: chatintegrations.Instance{ID: "instance"}}
			rateLogs := make(fileDeliveryTestLog, maxConcurrentFileDeliveries)
			pacer := delivery.NewPacer(0, slog.New(slog.NewTextHandler(rateLogs, nil)))
			send := func(ctx context.Context, channelID string) delivery.Result {
				sender := testEventSender(w, channelID)
				sender.generation, sender.pacer = "generation", pacer
				event := fileExportFixture()
				event.FileExport.ChannelID = channelID
				room := conversation.Conversation{SessionID: "workspace", Participants: []conversation.Participant{{Role: conversation.Primary}}}
				return sender.SendEvent(ctx, room, event)
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan delivery.Result, maxConcurrentFileDeliveries)
			defer func() {
				cancel()
				for range maxConcurrentFileDeliveries {
					<-done
				}
			}()
			for index := range maxConcurrentFileDeliveries {
				go func() { done <- send(ctx, "limited-"+strconv.Itoa(index)) }()
			}
			for range maxConcurrentFileDeliveries {
				_ = inboundReceive(t, attempts)
			}
			close(releaseResponses)
			for range maxConcurrentFileDeliveries {
				if line := inboundReceive(t, rateLogs); !strings.Contains(line, "reason=rate_limited") {
					t.Fatalf("missing provider retry confirmation: %s", line)
				}
			}
			fastCtx, cancelFast := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancelFast()
			if result := send(fastCtx, fast); result.Outcome != delivery.Delivered {
				t.Fatalf("the fifth room could not deliver while %s retries waited: %+v", phase, result)
			}
			if len(done) != 0 {
				t.Fatal("a limited request returned without waiting for its Retry-After")
			}
		})
	}
}
