package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

type fileTargetLinks struct {
	Links
	candidates func(string, string) ([]Link, error)
	checkpoint func(Link) (delivery.Checkpoint, error)
}

func (l fileTargetLinks) MattermostConversationLinks(_ context.Context, instance, room string) ([]Link, error) {
	return l.candidates(instance, room)
}

func (l fileTargetLinks) MattermostCheckpoint(_ context.Context, link Link) (OutputCheckpoint, error) {
	checkpoint, err := l.checkpoint(link)
	return OutputCheckpoint{Checkpoint: checkpoint}, err
}

func TestResolveChatFileTargetRequiresExactAuthorizedLink(t *testing.T) {
	tests := []struct {
		name       string
		links      int
		membership int
		disabled   bool
		unseeded   bool
		replaced   bool
		limit      int64
		want       error
	}{
		{name: "low provider limit", links: 1, limit: 4096},
		{name: "unset provider limit", links: 1},
		{name: "high provider limit", links: 1, limit: 100 << 20},
		{name: "missing", want: conversation.ErrNoChatFileTarget},
		{name: "ambiguous", links: 2, want: conversation.ErrAmbiguousChatFileTarget},
		{name: "owner no longer a member", links: 1, membership: http.StatusForbidden, want: conversation.ErrNoChatFileTarget},
		{name: "transient membership failure", links: 1, membership: http.StatusServiceUnavailable, want: statusError(http.StatusServiceUnavailable)},
		{name: "attachments disabled", links: 1, disabled: true, want: conversation.ErrNoChatFileTarget},
		{name: "not yet seeded", links: 1, unseeded: true, want: conversation.ErrNoChatFileTarget},
		{name: "link replaced", links: 1, replaced: true, want: conversation.ErrNoChatFileTarget},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			link := Link{Instance: "server", ChannelID: "channel", ConversationID: "room"}
			reads, checkpoints := 0, 0
			store := fileTargetLinks{
				candidates: func(instance, room string) ([]Link, error) {
					reads++
					if instance != link.Instance || room != link.ConversationID {
						t.Fatalf("lookup scope = %q, %q", instance, room)
					}
					return []Link{link, {Instance: "server", ChannelID: "other", ConversationID: "room"}}[:tc.links], nil
				},
				checkpoint: func(current Link) (delivery.Checkpoint, error) {
					checkpoints++
					if current != link {
						t.Fatalf("checkpoint link = %+v", current)
					}
					if tc.replaced {
						return delivery.Checkpoint{}, delivery.ErrLinkChanged
					}
					return delivery.Checkpoint{Generation: "generation", Seeded: !tc.unseeded}, nil
				},
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v4/channels/channel":
					_ = json.NewEncoder(w).Encode(channel{ID: "channel", Type: "P"})
				case "/api/v4/channels/channel/members/bot":
					w.WriteHeader(http.StatusOK)
				case "/api/v4/channels/channel/members/member":
					if tc.membership != 0 {
						w.WriteHeader(tc.membership)
					}
				case "/api/v4/config/client":
					attachments := "true"
					if tc.disabled {
						attachments = "false"
					}
					config := map[string]string{"MaxPostSize": "65535", "EnableFileAttachments": attachments}
					if tc.limit > 0 {
						config["MaxFileSize"] = strconv.FormatInt(tc.limit, 10)
					}
					_ = json.NewEncoder(w).Encode(config)
				default:
					t.Errorf("unexpected target lookup %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			s := New(Dependencies{Links: store})
			scope := chatintegrations.Instance{Provider: credentials.MattermostKind, ID: "provider-instance"}
			s.worker = &worker{service: s, ctx: t.Context(), owner: "owner", server: link.Instance,
				client: newClient(server.URL, "fixture"), config: credentials.MattermostConfig{BotID: "bot"}, scope: scope,
				bound: chatintegrations.Binding{Instance: scope, UserID: "member"}}
			if !s.CanOfferChatFileTool("owner") || s.CanOfferChatFileTool("another-owner") {
				t.Fatal("tool availability did not respect the bound owner")
			}
			if _, _, err := s.ResolveChatFileTarget(t.Context(), "another-owner", "room"); !errors.Is(err, conversation.ErrNoChatFileTarget) || reads != 0 {
				t.Fatalf("wrong owner reached storage: reads=%d err=%v", reads, err)
			}
			got, limit, err := s.ResolveChatFileTarget(t.Context(), "owner", "room")
			if !errors.Is(err, tc.want) || reads != 1 {
				t.Fatalf("target = %+v, %d, %v, want %v with one scoped lookup", got, limit, err, tc.want)
			}
			if tc.want != nil {
				if got != (conversation.FileExportRef{}) || limit != 0 {
					t.Fatalf("refusal resolved a destination: %+v, limit=%d", got, limit)
				}
				if (tc.links != 1 || tc.membership != 0 || tc.disabled) && checkpoints != 0 {
					t.Fatalf("unauthorized destination opened its checkpoint")
				}
				return
			}
			want := conversation.FileExportRef{Provider: credentials.MattermostKind, Instance: scope.ID,
				ChannelID: link.ChannelID, LinkGeneration: "generation"}
			if got != want || limit != tc.limit || checkpoints != 1 {
				t.Fatalf("target = %+v, %d, %d checkpoint calls; want %+v and limit %d", got, limit, checkpoints, want, tc.limit)
			}
		})
	}
}
