package mattermost

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestMattermostConfigureFencesTheBotTokenToItsServer(t *testing.T) {
	var wrongDestinationCalls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		wrongDestinationCalls.Add(1)
		out.WriteHeader(http.StatusUnauthorized)
	}))
	defer destination.Close()
	original := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v4/users/me" || req.Header.Get("Authorization") != "Bearer original-token" {
			t.Errorf("initial verification = %s, %q", req.URL.Path, req.Header.Get("Authorization"))
		}
		http.Redirect(out, req, destination.URL+"/redirect-target", http.StatusFound)
	}))
	defer original.Close()
	config := credentials.MattermostConfig{ServerURL: original.URL, PublicURL: "https://pandbox.example",
		BotID: "original-bot", BotUsername: "bot", BotToken: "original-token"}
	s := disconnectService(t, &disconnectCredentials{}, config)
	for _, tc := range []struct {
		server string
		want   error
	}{
		{destination.URL, ErrInvalidSettings},
		{original.URL, ErrBotVerification},
	} {
		_, err := s.Configure(t.Context(), "owner", SettingsInput{ServerURL: tc.server})
		if !errors.Is(err, tc.want) || wrongDestinationCalls.Load() != 0 {
			t.Fatalf("configure for %q = %v, unexpected destination requests=%d", tc.server, err, wrongDestinationCalls.Load())
		}
	}
}
