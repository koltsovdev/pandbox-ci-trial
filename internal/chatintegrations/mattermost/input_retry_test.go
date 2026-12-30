package mattermost

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestQueuedPostUsesCurrentTextAndAttachments(t *testing.T) {
	received := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "old", FileIDs: []string{"old-file"}}
	current := received
	current.Message = "edited"
	current.FileIDs = []string{"new-file"}
	f := fileFixture(t, current, func(_ context.Context, _, _, name string, _ []byte) (string, error) {
		return session.AttachmentPath(name), nil
	}, true, false)
	f.worker.onPost(f.worker.room("room"), received)
	request := inboundReceive(t, f.input)
	if request.Text != "edited" || !reflect.DeepEqual(request.Attachments, []string{attachmentName("new-file", "notes.txt")}) ||
		request.IdempotencyKey != f.worker.key("message", current.ID) || f.downloads.Load() != 1 {
		t.Fatalf("edited input = %+v, downloads = %d", request, f.downloads.Load())
	}
}

func TestQueuedPostSkipsDeletionBeforeFirstSend(t *testing.T) {
	received := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "old", FileIDs: []string{"file"}}
	current := received
	current.DeleteAt = 1
	f := fileFixture(t, current, nil, true, false)
	f.worker.onPost(f.worker.room("room"), received)
	if len(f.input) != 0 || len(f.notices) != 0 || f.downloads.Load() != 0 {
		t.Fatalf("deleted post caused %d sends, %d notices, %d downloads", len(f.input), len(f.notices), f.downloads.Load())
	}
}

func TestPostSendsTextAndGoodFilesAfterOneDefiniteRefusal(t *testing.T) {
	current := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "read the available file",
		FileIDs: []string{"large-metadata", "good-file"}}
	f := fileFixture(t, current, func(_ context.Context, _, _, name string, _ []byte) (string, error) {
		return session.AttachmentPath(name), nil
	}, true, false)
	f.worker.onPost(f.worker.room("room"), current)
	request := inboundReceive(t, f.input)
	if request.Text != current.Message || !reflect.DeepEqual(request.Attachments, []string{attachmentName("good-file", "notes.txt")}) {
		t.Fatalf("partial attachment input = %+v", request)
	}
	if len(f.notices) != 1 || !strings.Contains(<-f.notices, "larger than 10 MiB") || f.downloads.Load() != 1 {
		t.Fatalf("partial attachment refusal or transfer is missing")
	}
}

type inputAttemptFixture struct {
	Conversations
	send func(context.Context, conversation.SendRequest) (conversation.Message, error)
}

func (f inputAttemptFixture) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	return f.send(ctx, request)
}

func TestInputRetriesSameKeyAndBodyWithOneNotice(t *testing.T) {
	for _, tc := range []struct {
		name string
		errs []error
		want string
	}{
		{"inbox full", []error{conversation.ErrInboxFull, conversation.ErrUnconfirmed, nil}, "inbox of the agent is full"},
		{"unknown covers later refusal", []error{context.DeadlineExceeded, conversation.ErrUnavailable, nil}, "has not confirmed"},
	} {
		t.Run(tc.name, withVirtualTime(func(t *testing.T) {
			source := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "frozen"}
			f := fileFixture(t, source, nil, true, false)
			var requests []conversation.SendRequest
			r := f.worker.room("room")
			f.worker.service.deps.Conversations = inputAttemptFixture{Conversations: f.worker.service.deps.Conversations,
				send: func(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
					// The outgoing retry must not own the lock used by close
					// presentation, output resumption or Mattermost actions.
					if !r.mu.TryLock() {
						t.Fatal("input attempt held the room lock")
					}
					r.mu.Unlock()
					requests = append(requests, request)
					if len(requests) == 1 {
						edited := source
						edited.Message = "edited after the first attempt"
						f.current.Store(&edited)
					}
					return conversation.Message{}, tc.errs[len(requests)-1]
				}}
			f.worker.onPost(r, source)
			if len(requests) != len(tc.errs) || !reflect.DeepEqual(requests[0], requests[1]) || !reflect.DeepEqual(requests[1], requests[2]) ||
				requests[0].IdempotencyKey != f.worker.key("message", source.ID) || f.sourceReads.Load() != 1 {
				t.Fatalf("retry requests = %+v", requests)
			}
			if len(f.notices) != 1 || !strings.Contains(<-f.notices, tc.want) {
				t.Fatal("retry did not post exactly one notice")
			}
		}))
	}
}

func TestUnknownInputSettlesFromTerminalConversationKey(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		name := "key absent"
		if accepted {
			name = "key accepted"
		}
		t.Run(name, withVirtualTime(func(t *testing.T) {
			source := post{ID: "owner-post", ChannelID: "room", UserID: "new-owner", Message: "frozen"}
			f := fileFixture(t, source, nil, true, false)
			w, r := f.worker, f.worker.room("room")
			link, err := w.link(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			request := conversation.SendRequest{OwnerID: w.owner, ConversationID: link.ConversationID,
				To: conversation.Primary, Text: source.Message, IdempotencyKey: w.key("message", source.ID)}
			fixture := historyConversation{current: conversation.Conversation{ID: link.ConversationID, Status: conversation.StatusStopped}}
			var attempts int
			w.service.deps.Conversations = inputAttemptFixture{Conversations: fixture,
				send: func(_ context.Context, got conversation.SendRequest) (conversation.Message, error) {
					if !reflect.DeepEqual(got, request) {
						t.Fatalf("replayed a different request: %+v", got)
					}
					attempts++
					switch attempts {
					case 1:
						return conversation.Message{}, conversation.ErrUnconfirmed
					case 2:
						return conversation.Message{}, conversation.ErrStopped
					case 3:
						if accepted {
							return conversation.Message{ID: "accepted"}, nil
						}
						return conversation.Message{}, conversation.ErrStopped
					default:
						f.worker.cancel()
						return conversation.Message{}, conversation.ErrUnconfirmed
					}
				}}
			generation, err := w.roomGeneration(t.Context(), r, link)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.sendRoomInput(t.Context(), r, commandTarget{source, link, generation}, request, "the agent"); err != nil || attempts != 3 {
				t.Fatalf("terminal key result: %v (%d attempts)", err, attempts)
			}
			if got := inboundReceive(t, f.notices); !strings.Contains(got, "has not confirmed") {
				t.Fatalf("first notice = %q", got)
			}
			if !accepted {
				if got := inboundReceive(t, f.notices); !strings.Contains(got, "could not confirm this message’s outcome. The original room stopped") {
					t.Fatalf("terminal refusal = %q", got)
				}
			}
			if len(f.notices) != 0 {
				t.Fatal("extra notice after the terminal key was settled")
			}
		}))
	}
}
