package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestMattermostChannelHeaderSettingsRoundTrip(t *testing.T) {
	const origin = "https://pandbox.example.test"
	auth, vault := chatServices(t, &chatCredentials{})
	remote := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v4/users/me":
			json.NewEncoder(out).Encode(map[string]any{"id": "bot", "username": "pandbox", "is_bot": true})
		case "/api/v4/config/client":
			json.NewEncoder(out).Encode(map[string]string{"MaxPostSize": "16383"})
		default:
			t.Errorf("unexpected Mattermost request: %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer remote.Close()
	deps := mattermost.Dependencies{Credentials: vault, PublicOrigin: origin}
	handler := chatHandler(t, mattermost.New(deps), auth, origin)
	check := func(method string, body any, mode credentials.ChannelHeaderMode) {
		t.Helper()
		response := chatRequest(t, handler, method, mattermostRoute, origin, chatOwnerCookie, "", body)
		var settings mattermost.Settings
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &settings) != nil || settings.ChannelHeaderMode != mode {
			t.Fatalf("%s got %d %s, want 200 and %q", method, response.Code, response.Body, mode)
		}
	}
	check(http.MethodGet, nil, credentials.ChannelHeaderOff)
	check(http.MethodPut, map[string]string{"server_url": remote.URL, "bot_token": "fixture-token"}, credentials.ChannelHeaderOff)
	for _, mode := range []credentials.ChannelHeaderMode{credentials.ChannelHeaderFull, credentials.ChannelHeaderWithoutContext, credentials.ChannelHeaderOff} {
		check(http.MethodPut, map[string]string{"server_url": remote.URL, "channel_header_mode": string(mode)}, mode)
		handler = chatHandler(t, mattermost.New(deps), auth, origin)
		check(http.MethodGet, nil, mode)
		check(http.MethodPut, map[string]string{"server_url": remote.URL}, mode)
	}
	response := chatRequest(t, handler, http.MethodPut, mattermostRoute, origin, chatOwnerCookie, "",
		map[string]string{"server_url": remote.URL, "channel_header_mode": "invalid"})
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_mattermost_settings") {
		t.Fatalf("invalid enum got %d %s", response.Code, response.Body)
	}
	check(http.MethodGet, nil, credentials.ChannelHeaderOff)
}
