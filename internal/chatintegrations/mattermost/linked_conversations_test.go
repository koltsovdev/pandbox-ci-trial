package mattermost

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type linkedConversationStore struct {
	Links
	list func(string) ([]Link, error)
}

func (s linkedConversationStore) MattermostLinks(_ context.Context, instance string) ([]Link, error) {
	return s.list(instance)
}

func TestLinkedConversationsVerifiesMattermostBinding(t *testing.T) {
	storeError := errors.New("store unavailable")
	for _, tc := range []struct {
		name      string
		requester string
		unbound   bool
		cancelled bool
		replaced  bool
		storeErr  error
		wantErr   error
		wantRead  bool
		want      map[string]bool
	}{
		{name: "current owner", requester: "owner", wantRead: true, want: map[string]bool{"visible": true}},
		{name: "different owner", requester: "other"},
		{name: "unbound", requester: "owner", unbound: true},
		{name: "cancelled worker", requester: "owner", cancelled: true},
		{name: "worker replaced during read", requester: "owner", replaced: true, wantRead: true, wantErr: chatintegrations.ErrConversationLinksUnavailable},
		{name: "store error", requester: "owner", storeErr: storeError, wantRead: true, wantErr: storeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			s := New(Dependencies{})
			scope := chatintegrations.Instance{Provider: credentials.MattermostKind, ID: "scoped-server"}
			s.worker = &worker{service: s, ctx: ctx, owner: "owner", server: "server", scope: scope}
			if !tc.unbound {
				s.worker.bound = chatintegrations.Binding{Instance: scope, UserID: "bound-user"}
			}
			if tc.cancelled {
				cancel()
			}
			read := false
			s.deps.Links = linkedConversationStore{list: func(instance string) ([]Link, error) {
				read = true
				if instance != "server" {
					t.Fatalf("lookup instance = %q", instance)
				}
				if tc.replaced {
					s.mu.Lock()
					s.worker = nil
					s.mu.Unlock()
				}
				return []Link{
					{Instance: "server", ChannelID: "channel", ConversationID: "visible"},
					{Instance: "foreign", ChannelID: "channel", ConversationID: "foreign"},
					{Instance: "server", ConversationID: "empty-channel"},
					{Instance: "server", ChannelID: "channel"},
				}, tc.storeErr
			}}
			got, err := s.LinkedConversations(t.Context(), tc.requester)
			if read != tc.wantRead || !maps.Equal(got, tc.want) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("links = %v, read = %v, error = %v", got, read, err)
			}
		})
	}
}

func TestLinkedConversationsDistinguishesMissingMattermostWorkerFromNoSettings(t *testing.T) {
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(&inboundCredentials{}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	var savedLinks []Link
	s := New(Dependencies{Credentials: vault, Links: linkedConversationStore{list: func(string) ([]Link, error) {
		return savedLinks, nil
	}}})
	assertIntegration := func(owner string, want chatintegrations.ConversationIntegration) {
		t.Helper()
		links := chatintegrations.ReadConversationLinks(t.Context(), owner, s.LinkedConversations, nil)
		if got := links.Integration("visible"); got != want {
			t.Fatalf("%s integration = %q, want %q", owner, got, want)
		}
	}
	assertIntegration("owner", chatintegrations.IntegrationAPI)
	config := credentials.MattermostConfig{ServerURL: "https://mattermost.example", PublicURL: "https://pandbox.example",
		BotID: "bot", BotToken: "test-bot", BoundUserID: "bound"}
	if err := s.save(t.Context(), "owner", config); err != nil {
		t.Fatal(err)
	}
	savedLinks = []Link{{Instance: "server", ChannelID: "room", ConversationID: "visible"}}
	assertIntegration("owner", chatintegrations.IntegrationUnknown)
	assertIntegration("other", chatintegrations.IntegrationAPI)
	scope := instance(config)
	installWorker := func(ctx context.Context) {
		s.worker = &worker{service: s, ctx: ctx, owner: "owner", server: "server", scope: scope,
			bound: chatintegrations.Binding{Instance: scope, UserID: "bound"}}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	installWorker(ctx)
	assertIntegration("owner", chatintegrations.IntegrationUnknown)
	installWorker(t.Context())
	assertIntegration("owner", chatintegrations.IntegrationMattermost)
	savedLinks = nil
	assertIntegration("owner", chatintegrations.IntegrationAPI)
}
