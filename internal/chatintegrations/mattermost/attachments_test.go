package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

type attachmentConversations struct {
	inboundConversations
	wrongRoom bool
}

func (c attachmentConversations) Get(_ context.Context, _, id string) (conversation.Conversation, error) {
	if c.wrongRoom {
		id = "another-room"
	}
	return conversation.Conversation{ID: id, SessionID: "linked-sandbox", Status: conversation.StatusActive}, nil
}

type attachmentUpload func(context.Context, string, string, string, []byte) (string, error)

func (upload attachmentUpload) UploadFile(ctx context.Context, owner, sandbox, name string, data []byte) (string, error) {
	return upload(ctx, owner, sandbox, name, data)
}

type incomingFileFixture struct {
	worker      *worker
	input       chan conversation.SendRequest
	notices     chan string
	downloads   atomic.Int32
	sourceReads atomic.Int32
	current     atomic.Pointer[post]
}

func fileFixture(t *testing.T, sourcePost post, upload attachmentUpload, member, wrongRoom bool) *incomingFileFixture {
	t.Helper()
	f := &incomingFileFixture{input: make(chan conversation.SendRequest, 8), notices: make(chan string, 8)}
	f.current.Store(&sourcePost)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/room":
			_ = reply.Encode(channel{ID: "room", Type: "P"})
		case "/api/v4/channels/room/members/new-bot":
		case "/api/v4/channels/room/members/new-owner":
			if !member {
				out.WriteHeader(http.StatusForbidden)
			}
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/posts/" + sourcePost.ID:
			f.sourceReads.Add(1)
			_ = reply.Encode(f.current.Load())
		case "/api/v4/posts":
			var sent post
			_ = json.NewDecoder(req.Body).Decode(&sent)
			if sent.Message != "Pandbox" {
				f.notices <- sent.Message
			}
			_ = reply.Encode(post{ID: "controls"})
		case "/api/v4/posts/controls/patch":
		default:
			file, isFile := strings.CutPrefix(req.URL.Path, "/api/v4/files/")
			if !isFile {
				t.Errorf("unexpected request: %s", req.URL.Path)
				http.NotFound(out, req)
				return
			}
			f.serveFile(out, sourcePost, file)
		}
	}))
	t.Cleanup(server.Close)
	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: server.URL, BotID: "new-bot", BotUsername: "pandbox", BotToken: "new-bot-token", BoundUserID: "new-owner"}
	service := disconnectService(t, &disconnectCredentials{}, config)
	service.deps.Links = inboundLinks{}
	service.deps.Conversations = attachmentConversations{inboundConversations: inboundConversations{input: f.input}, wrongRoom: wrongRoom}
	service.deps.Attachments = upload
	f.worker = connectMembershipTestWorker(t, service, server.URL)
	return f
}

func (f *incomingFileFixture) serveFile(out http.ResponseWriter, sourcePost post, file string) {
	if id, metadata := strings.CutSuffix(file, "/info"); metadata {
		size := int64(4)
		if id == "large-metadata" {
			size = session.MaxUploadBytes + 1
		}
		_ = json.NewEncoder(out).Encode(fileInfo{ID: id, PostID: sourcePost.ID, ChannelID: sourcePost.ChannelID, Name: `..\notes.txt`, Size: &size})
		return
	}
	f.downloads.Add(1)
	switch file {
	case "large-body":
		_, _ = io.WriteString(out, strings.Repeat("x", session.MaxUploadBytes+1))
	case "broken-body":
		out.Header().Set("Content-Length", "4")
		_, _ = io.WriteString(out, "x")
	default:
		_, _ = io.WriteString(out, "file")
	}
}

func TestFileOnlyAndSameNamedFilesUseStableSessionNames(t *testing.T) {
	for _, text := range []string{"", "Use the files", "status please"} {
		t.Run(text, func(t *testing.T) { checkStableSessionNames(t, text) })
	}
}

func checkStableSessionNames(t *testing.T, text string) {
	t.Helper()
	ownerPost := post{ID: "owner-post", UserID: "new-owner", ChannelID: "room", Message: text, FileIDs: []string{"file-a", "file-b", "file-a"}}
	var names []string
	f := fileFixture(t, ownerPost, func(_ context.Context, owner, sandbox, name string, data []byte) (string, error) {
		if owner != "owner" || sandbox != "linked-sandbox" || string(data) != "file" {
			t.Fatalf("wrong upload destination: %q %q %q", owner, sandbox, data)
		}
		if normalized, valid := session.AttachmentName(name); !valid || normalized != name || !strings.HasSuffix(name, "-notes.txt") {
			t.Fatalf("invalid attachment name: %q", name)
		}
		names = append(names, name)
		return session.AttachmentPath(name), nil
	}, true, false)
	r := f.worker.room("room")
	f.worker.onPost(r, ownerPost)
	first := inboundReceive(t, f.input)
	f.worker.onPost(r, ownerPost)
	second := inboundReceive(t, f.input)
	if len(names) != 4 || names[0] == names[1] || !slices.Equal(names[:2], names[2:]) || f.downloads.Load() != 4 {
		t.Fatalf("files were not uniquely and stably materialized: %v, downloads=%d", names, f.downloads.Load())
	}
	if first.Text != text || second.Text != text || first.IdempotencyKey != second.IdempotencyKey ||
		first.ConversationID != "room-conversation" || !slices.Equal(first.Attachments, []string{names[0], names[1], names[0]}) ||
		!slices.Equal(first.Attachments, second.Attachments) {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
}

func TestFilesRequireProofAndACompleteUpload(t *testing.T) {
	for _, test := range []struct {
		name            string
		files           []string
		wrongRoom       bool
		wrongPost       bool
		nonMember       bool
		nonOwner        bool
		downloads       int32
		failedUpload    bool
		noticeSubstring string
	}{
		{name: "eleven files", files: make([]string, 11), noticeSubstring: "at most 10 files"},
		{name: "large metadata", files: []string{"large-metadata"}, noticeSubstring: "10 MiB"},
		{name: "underreported body", files: []string{"large-body"}, downloads: 1, noticeSubstring: "10 MiB"},
		{name: "broken body", files: []string{"broken-body"}, downloads: 3, noticeSubstring: "upload the files in Pandbox"},
		{name: "wrong room", files: []string{"file-a"}, wrongRoom: true, noticeSubstring: "not sent"},
		{name: "wrong post channel", files: []string{"file-a"}, wrongPost: true, noticeSubstring: "not sent"},
		{name: "non-member", files: []string{"file-a"}, nonMember: true},
		{name: "non-owner", files: []string{"file-a"}, nonOwner: true},
		{name: "second upload fails", files: []string{"file-a", "file-b"}, downloads: 2, failedUpload: true, noticeSubstring: "not sent"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ownerPost := post{ID: "owner-post", UserID: "new-owner", ChannelID: "room", FileIDs: test.files}
			source := ownerPost
			if test.wrongPost {
				source.ChannelID = "different-channel"
			}
			if test.nonOwner {
				ownerPost.UserID = "stranger"
			}
			uploads := 0
			f := fileFixture(t, source, func(context.Context, string, string, string, []byte) (string, error) {
				uploads++
				if !test.failedUpload || uploads == 2 {
					return "", errors.New("upload refused")
				}
				return "", nil
			}, !test.nonMember, test.wrongRoom)
			f.worker.onPost(f.worker.room("room"), ownerPost)
			if len(f.input) != 0 || f.downloads.Load() != test.downloads || (!test.failedUpload && uploads != 0) || (test.failedUpload && uploads != 2) {
				t.Fatalf("got %d sends, %d downloads, %d uploads", len(f.input), f.downloads.Load(), uploads)
			}
			if test.noticeSubstring == "" {
				if len(f.notices) != 0 {
					t.Fatal("unverified user received a notice")
				}
			} else if got := inboundReceive(t, f.notices); !strings.Contains(got, test.noticeSubstring) {
				t.Fatalf("wrong refusal: %q", got)
			}
		})
	}
}

func TestDisconnectDuringFileUploadFencesMessageAdmission(t *testing.T) {
	ownerPost := post{ID: "owner-post", UserID: "new-owner", ChannelID: "room", FileIDs: []string{"file-a"}}
	entered := make(chan struct{}, 1)
	f := fileFixture(t, ownerPost, func(ctx context.Context, _, _, _ string, _ []byte) (string, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return "", nil // the upload may already have reached the sandbox
	}, true, false)
	done := make(chan struct{}, 1)
	go func() {
		f.worker.onPost(f.worker.room("room"), ownerPost)
		done <- struct{}{}
	}()
	_ = inboundReceive(t, entered)
	if err := f.worker.service.Disconnect(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	_ = inboundReceive(t, done)
	if len(f.input) != 0 {
		t.Fatal("disconnected worker admitted a post after upload")
	}
	if len(f.notices) != 0 {
		t.Fatal("disconnected worker sent a notice")
	}
}

func TestInboundBudgetExpiryReportsUnsentPost(t *testing.T) {
	ownerPost := post{ID: "owner-post", UserID: "new-owner", ChannelID: "room", Message: "Work"}
	f := fileFixture(t, ownerPost, nil, true, false)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	f.worker.sendPost(ctx, f.worker.room("room"), Link{}, ownerPost)
	if got := inboundReceive(t, f.notices); !strings.Contains(got, "Your post was not sent to the agent.") || len(f.input) != 0 {
		t.Fatalf("timed-out input: notice=%q, admissions=%d", got, len(f.input))
	}
}
