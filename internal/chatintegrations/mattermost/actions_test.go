package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

type uncertainLinkStore struct{ Links }

func (uncertainLinkStore) MattermostLink(context.Context, string, string) (Link, error) {
	return Link{}, ErrNoLink
}
func (uncertainLinkStore) InsertMattermostLinkAt(context.Context, Link, uint64) error {
	return errors.New("link outcome unknown")
}

type uncertainCreate struct {
	Conversations
	entered chan conversation.CreateRequest
	finish  chan struct{}
	room    conversation.Conversation
	err     error
}

func (c uncertainCreate) Create(ctx context.Context, req conversation.CreateRequest) (conversation.Conversation, error) {
	c.entered <- req
	select {
	case <-c.finish:
		return c.room, c.err
	case <-ctx.Done():
		return conversation.Conversation{}, ctx.Err()
	}
}

func TestSignedCreateRunsOnceAndReportsUncertainLink(t *testing.T) {
	checkSignedCreateNotice(t, conversation.Conversation{ID: "known-room"}, nil,
		"Pandbox created this room but could not confirm its link to this channel. Check Pandbox before starting New again.")
}

func TestSignedCreateNamesUnconfirmedAndRefusedRooms(t *testing.T) {
	room := conversation.Conversation{ID: "known-room", SessionID: "sandbox-id"}
	t.Run("unconfirmed creation", func(t *testing.T) {
		checkSignedCreateNotice(t, room, conversation.ErrUnconfirmed,
			"Pandbox could not confirm creation of himalia. Check Pandbox before starting New again.")
	})
	t.Run("refused attachment", func(t *testing.T) {
		checkSignedCreateNotice(t, room, conversation.ErrMattermostAttachRefused,
			"Pandbox kept himalia but could not attach it to this channel.")
	})
}

func checkSignedCreateNotice(t *testing.T, room conversation.Conversation, createErr error, want string) {
	t.Helper()
	posts := make(chan string, 4)
	var applied atomic.Pointer[actionUpdate]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/channels/channel":
			_ = json.NewEncoder(w).Encode(channel{ID: "channel", Type: "P"})
		case "/api/v4/channels/channel/members/chat-bot", "/api/v4/channels/channel/members/chat-owner":
			w.WriteHeader(http.StatusOK)
		case "/api/v4/posts/controls/patch":
			applied.Store(nil)
		case "/api/v4/posts/controls":
			var p post
			if update := applied.Load(); update != nil {
				p.Props = update.Props
			}
			_ = json.NewEncoder(w).Encode(p)
		case "/api/v4/posts":
			var p post
			_ = json.NewDecoder(r.Body).Decode(&p)
			posts <- p.Message
			_ = json.NewEncoder(w).Encode(post{ID: "controls"})
		default:
			t.Errorf("unexpected Mattermost request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	engine := uncertainCreate{entered: make(chan conversation.CreateRequest, 2), finish: make(chan struct{}), room: room, err: createErr}
	fixture := &roomSettingsFixture{}
	fixture.seedRecent(t)
	s := New(Dependencies{Links: uncertainLinkStore{}, Conversations: engine, Profiles: fixture, Sandboxes: roomNameTestSandbox{},
		Integrations: func(context.Context, string) (integrations.Status, error) {
			var status integrations.Status
			status.Codex.CanLaunch = true
			return status, nil
		}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	instance := chatintegrations.Instance{Provider: "mattermost", ID: "verified-instance"}
	w := &worker{service: s, ctx: ctx, client: newClient(server.URL, "bot"), scope: instance, owner: "owner",
		config: credentials.MattermostConfig{PublicURL: server.URL, BotID: "chat-bot"},
		bound:  chatintegrations.Binding{Instance: instance, UserID: "chat-owner"}}
	s.worker = w
	r := w.room("channel")
	r.postID = "controls"
	agent, _ := agents.Lookup(agents.Codex)
	model := agent.Models[0]
	w.chooseWizardEffort(ctx, r, wizard{profile: fixture.profile}, conversation.Primary, agent, model, conversation.AgentSpec{Kind: agent.Kind, Model: model.ID})
	var action string
	for id, item := range r.interaction.choices {
		if item.label == "Low" {
			action = id
		}
	}
	request := ActionRequest{UserID: "chat-owner", ChannelID: r.id, PostID: r.postID,
		Context: actionContext{Action: action, Signature: w.signature("chat-owner", r.id, r.postID, action)}}
	other := request
	other.UserID = "channel-member"
	if _, err := s.Action(other); !errors.Is(err, ErrActionForbidden) {
		t.Fatalf("other user could act: %v", err)
	}
	tampered := request
	tampered.PostID = "other-post"
	if result, err := s.Action(tampered); err != nil || result.EphemeralText == "" {
		t.Fatal("signed action escaped its post")
	}
	response, err := s.Action(request)
	if err != nil || response.EphemeralText != "" {
		t.Fatalf("current action was rejected: %+v %v", response, err)
	}
	checkPendingActionUpdate(t, response, request, "Low", controlPostText)
	applied.Store(response.Update)
	select {
	case req := <-engine.entered:
		if want := w.key("create", action); req.IdempotencyKey != want {
			t.Fatalf("idempotency key = %q, want %q", req.IdempotencyKey, want)
		}
	case <-time.After(time.Second):
		t.Fatal("create did not reach V1")
	}
	if result, err := s.Action(request); err != nil || result.EphemeralText == "" {
		t.Fatal("second press was accepted")
	}
	close(engine.finish)
	w.tasks.Wait()
	if len(engine.entered) != 0 {
		t.Fatal("adapter started another create after the uncertain link")
	}
	select {
	case message := <-posts:
		if message != want {
			t.Fatalf("uncertain result = %q", message)
		}
	default:
		t.Fatal("missing uncertain result")
	}
}

func checkPendingActionUpdate(t *testing.T, response ActionResponse, action ActionRequest, label, message string) {
	t.Helper()
	var wire struct {
		Update *struct {
			Message string
			Props   struct {
				Pending     string `json:"pandbox_pending_action"`
				Attachments []attachment
			}
		}
	}
	body, err := json.Marshal(response)
	if err != nil || json.Unmarshal(body, &wire) != nil || wire.Update == nil || wire.Update.Message != message ||
		wire.Update.Props.Pending != action.Context.Action {
		t.Fatalf("invalid pending action response: %s, %v", body, err)
	}
	clicked := 0
	for _, group := range wire.Update.Props.Attachments {
		for _, button := range group.Actions {
			if !button.Disabled || len(button.Options) != 1 || button.Options[0] != (buttonOption{Text: "ActionExecutingMessage", Value: actionLoadingText}) {
				t.Fatalf("button %q can be clicked during the action or lacks its spinner: %+v", button.Name, button)
			}
			if button.ID == action.Context.Action {
				clicked++
				if button.Style != "primary" || button.Name != buttonLabel(label) || strings.Contains(group.Text, actionLoadingText) != (message == controlPostText) {
					t.Fatalf("pending selection %q: %+v, text %q", label, button, group.Text)
				}
			}
		}
	}
	if clicked != 1 {
		t.Fatalf("pending response selects %d instances of %q", clicked, label)
	}
}
