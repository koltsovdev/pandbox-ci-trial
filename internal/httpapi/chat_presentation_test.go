package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type chatPresentationFixture struct {
	provider installation.ChatProvider
	writes   int
}

func (*chatPresentationFixture) LoadChatPresentation(_ context.Context, _ string, provider installation.ChatProvider) (installation.ChatPresentation, error) {
	return (installation.ChatPresentationPatch{}).Effective(provider), nil
}

func (s *chatPresentationFixture) SaveChatPresentation(_ context.Context, owner string, provider installation.ChatProvider, patch installation.ChatPresentationPatch) (installation.ChatPresentation, error) {
	if owner != auth.OwnerID {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	s.provider = provider
	s.writes++
	return patch.Effective(provider), nil
}

func TestChatPresentationRoutesRequireOwnerAndLeaveCredentialsAlone(t *testing.T) {
	credentials := &telegramSettingsStore{}
	owner, vault := chatServices(t, credentials)
	store := &chatPresentationFixture{}
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = owner
	cfg.PublicOrigin = telegramOrigin
	cfg.Telegram = telegram.New(telegram.Dependencies{Credentials: vault, Presentation: store})
	cfg.Mattermost = mattermost.New(mattermost.Dependencies{Credentials: vault, Presentation: store})
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []installation.ChatProvider{installation.ChatMattermost, installation.ChatTelegram} {
		t.Run(string(provider), func(t *testing.T) {
			route := "/api/v1/integrations/" + string(provider) + "/presentation"
			payload := map[string]any{"author_display": "bot_only", "disabled_message_sources": []string{"peer", "peers"}}
			for _, tc := range []struct {
				origin, cookie, bearer string
				want                   int
			}{
				{telegramOrigin, "", "service", 403},
				{"https://elsewhere.example", chatOwnerCookie, "", 403},
			} {
				writes := store.writes
				response := chatRequest(t, handler, http.MethodPatch, route, tc.origin, tc.cookie, tc.bearer, payload)
				if response.Code != tc.want || store.writes != writes {
					t.Fatalf("untrusted write: %d, writes=%d", response.Code, store.writes)
				}
			}
			invalid := map[string]any{"author_display": "automatic"}
			if provider == installation.ChatMattermost {
				invalid = map[string]any{"thinking_details": false}
			}
			writes := store.writes
			for _, input := range []map[string]any{
				{"bot_token": "not permitted here"}, invalid, {},
				{"disabled_message_sources": []string{"primary"}},
				{"disabled_message_sources": []string{"input"}},
				{"disabled_message_sources": []string{"peer", "peer"}},
				{"disabled_message_sources": []string{"sandbox"}},
				{"disabled_message_sources": []string{"thinking"}},
				{"disabled_message_sources": []string{"unknown"}},
				{"disabled_message_sources": nil},
			} {
				response := chatRequest(t, handler, http.MethodPatch, route, telegramOrigin, chatOwnerCookie, "", input)
				if response.Code != 400 || store.writes != writes {
					t.Fatalf("invalid settings: %d, writes=%d", response.Code, store.writes)
				}
			}
			oldClient := chatRequest(t, handler, http.MethodPatch, route, telegramOrigin, chatOwnerCookie, "",
				map[string]any{"author_display": "bot_only", "delivery_reactions": false})
			if oldClient.Code != http.StatusBadRequest || store.writes != writes ||
				!strings.Contains(oldClient.Body.String(), `"code":"invalid_json"`) {
				t.Fatalf("obsolete field reached the settings store: HTTP %d, writes=%d", oldClient.Code, store.writes)
			}
			response := chatRequest(t, handler, http.MethodPatch, route, telegramOrigin, chatOwnerCookie, "", payload)
			var prefs installation.ChatPresentation
			if err := json.Unmarshal(response.Body.Bytes(), &prefs); err != nil || response.Code != 200 ||
				prefs.AuthorDisplay != installation.ChatAuthorBot ||
				prefs.DisabledMessageSources != installation.ChatMessagePeer|installation.ChatMessageBetweenAgents ||
				store.provider != provider || store.writes != writes+1 ||
				response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("owner's preference did not apply: HTTP %d, response %+v, store %+v", response.Code, prefs, store)
			}
		})
	}
	if credentials.reads != 0 || credentials.writes != 0 {
		t.Fatalf("presentation touched credentials: reads=%d, writes=%d", credentials.reads, credentials.writes)
	}
}
