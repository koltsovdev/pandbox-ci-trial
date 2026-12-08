package telegram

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
	list func(string, int64) ([]Link, error)
}

func (s linkedConversationStore) TelegramLinks(_ context.Context, owner string, bot int64) ([]Link, error) {
	return s.list(owner, bot)
}

func TestLinkedConversationsVerifiesTelegramBinding(t *testing.T) {
	storeError := errors.New("store unavailable")
	for _, tc := range []struct {
		name      string
		requester string
		unbound   bool
		cancelled bool
		rebound   bool
		storeErr  error
		wantErr   error
		wantRead  bool
		want      map[string]bool
	}{
		{name: "current owner", requester: "owner", wantRead: true, want: map[string]bool{"visible": true}},
		{name: "different owner", requester: "other"},
		{name: "unbound", requester: "owner", unbound: true},
		{name: "cancelled worker", requester: "owner", cancelled: true},
		{name: "rebound during read", requester: "owner", rebound: true, wantRead: true, wantErr: chatintegrations.ErrConversationLinksUnavailable},
		{name: "store error", requester: "owner", storeErr: storeError, wantRead: true, wantErr: storeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			s := New(Dependencies{})
			w := &worker{service: s, ctx: ctx, owner: "owner", config: credentials.TelegramConfig{BotID: 17}}
			s.worker = w
			if !tc.unbound {
				w.bound.Store(20)
			}
			if tc.cancelled {
				cancel()
			}
			read := false
			s.deps.Links = linkedConversationStore{list: func(owner string, bot int64) ([]Link, error) {
				read = true
				if owner != "owner" || bot != 17 {
					t.Fatalf("lookup binding = %q, %d", owner, bot)
				}
				if tc.rebound {
					w.bound.Store(21)
				}
				return []Link{
					{OwnerID: "owner", BotID: 17, ChatID: -99, ConversationID: "visible"},
					{OwnerID: "foreign", BotID: 17, ChatID: -99, ConversationID: "foreign-owner"},
					{OwnerID: "owner", BotID: 18, ChatID: -99, ConversationID: "foreign-bot"},
					{OwnerID: "owner", BotID: 17, ConversationID: "empty-chat"},
					{OwnerID: "owner", BotID: 17, ChatID: -99},
				}, tc.storeErr
			}}
			got, err := s.LinkedConversations(t.Context(), tc.requester)
			if read != tc.wantRead || !maps.Equal(got, tc.want) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("links = %v, read = %v, error = %v", got, read, err)
			}
		})
	}
}

func TestLinkedConversationsDistinguishesMissingTelegramWorkerFromNoSettings(t *testing.T) {
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(&vaultRepository{}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	var savedLinks []Link
	s := New(Dependencies{Credentials: vault, Links: linkedConversationStore{list: func(string, int64) ([]Link, error) {
		return savedLinks, nil
	}}})
	assertIntegration := func(owner string, want chatintegrations.ConversationIntegration) {
		t.Helper()
		links := chatintegrations.ReadConversationLinks(t.Context(), owner, nil, s.LinkedConversations)
		if got := links.Integration("visible"); got != want {
			t.Fatalf("%s integration = %q, want %q", owner, got, want)
		}
	}
	assertIntegration("owner", chatintegrations.IntegrationAPI)
	config := credentials.TelegramConfig{BotID: testBot, BotToken: botToken, Username: "fixture_bot", BoundUserID: testOwner}
	if err := s.save(t.Context(), "owner", config); err != nil {
		t.Fatal(err)
	}
	savedLinks = []Link{{OwnerID: "owner", BotID: testBot, ChatID: -99, ConversationID: "visible"}}
	assertIntegration("owner", chatintegrations.IntegrationUnknown)
	assertIntegration("other", chatintegrations.IntegrationAPI)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := &worker{service: s, ctx: ctx, owner: "owner", config: config}
	w.bound.Store(testOwner)
	s.worker = w
	assertIntegration("owner", chatintegrations.IntegrationUnknown)
	w = &worker{service: s, ctx: t.Context(), owner: "owner", config: config}
	w.bound.Store(testOwner)
	s.worker = w
	assertIntegration("owner", chatintegrations.IntegrationTelegram)
	savedLinks = nil
	assertIntegration("owner", chatintegrations.IntegrationAPI)
}
