package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

const mattermostRoute = "/api/v1/integrations/mattermost"
const chatOwnerCookie = "chat-test-owner"

type chatCredentials struct {
	credentials.Repository
	mu     sync.Mutex
	record credentials.Record
}

func (r *chatCredentials) UpsertCredential(_ context.Context, record credentials.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record = record
	return nil
}

func (r *chatCredentials) CredentialByID(_ context.Context, id string) (credentials.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.record.ID == "" || r.record.ID != id {
		return credentials.Record{}, credentials.ErrNotFound
	}
	return r.record, nil
}

func (r *chatCredentials) DeleteCredentialVersion(_ context.Context, owner, id string, ciphertext []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.record.OwnerID != owner || r.record.ID != id || !bytes.Equal(r.record.Ciphertext, ciphertext) {
		return false, nil
	}
	r.record = credentials.Record{}
	return true, nil
}

func chatServices(t *testing.T, repository credentials.Repository) (*auth.Service, *credentials.Service) {
	t.Helper()
	now := time.Now().UTC()
	authService, err := auth.NewService(&tokenActionStore{
		owner: auth.Owner{ID: auth.OwnerID, Username: "owner", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "chat-session", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", chatOwnerCookie),
			SessionVersion: 1, FactorGeneration: 1, FullLoginAt: now, PasswordVerifiedAt: now, MFAVerifiedAt: &now, ExpiresAt: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	credentialService, err := credentials.NewService(repository, cipher)
	if err != nil {
		t.Fatal(err)
	}
	return authService, credentialService
}

func chatHandler(t *testing.T, service *mattermost.Service, owner *auth.Service, origin string) http.Handler {
	t.Helper()
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = owner
	cfg.PublicOrigin = origin
	cfg.Mattermost = service
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func chatRequest(t *testing.T, handler http.Handler, method, url, origin, cookie, bearer string, input any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, url, bytes.NewReader(body))
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func TestMattermostSettingsRequireOwnerAndHideToken(t *testing.T) {
	owner, vault := chatServices(t, &chatCredentials{})
	const public = "https://v1.example.test"
	const secret = "chat-token-canary"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("verification made a non-read request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v4/users/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "bot-id", "is_bot": true, "username": "pandbox"})
		case "/api/v4/config/client":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"MaxPostSize": "16383", "EnablePostUsernameOverride": "false", "EnablePostIconOverride": "true",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	service := mattermost.New(mattermost.Dependencies{Credentials: vault, PublicOrigin: public, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	handler := chatHandler(t, service, owner, public)
	input := mattermost.SettingsInput{ServerURL: remote.URL, BotToken: secret}
	for _, tc := range []struct {
		method, path, origin, cookie, bearer string
		input                                any
		status                               int
	}{
		{"GET", "", "", "", "", nil, 401},
		{"PUT", "", public, "", "", input, 401},
		{"DELETE", "", public, "", "", nil, 401},
		{"PUT", "", "https://elsewhere.example", chatOwnerCookie, "", input, 403},
		{"PUT", "", public, "", "service", input, 403},
		{"POST", "/binding-code", public, "", "service", nil, 403},
		{"POST", "/binding-code", public, chatOwnerCookie, "", nil, 409},
		{"PUT", "", public, chatOwnerCookie, "", mattermost.SettingsInput{}, 400},
		{"PUT", "", public, chatOwnerCookie, "", input, 200},
		{"GET", "", public, chatOwnerCookie, "", nil, 200},
		{"POST", "/binding-code", public, chatOwnerCookie, "", nil, 200},
		{"DELETE", "", public, "", "service", nil, 403},
		{"DELETE", "", "https://elsewhere.example", chatOwnerCookie, "", nil, 403},
		{"DELETE", "", public, chatOwnerCookie, "", nil, 204},
		{"DELETE", "", public, chatOwnerCookie, "", nil, 204},
		{"POST", "/action", "", "", "", map[string]any{"user_id": "owner", "channel_id": "channel", "post_id": "post",
			"context": map[string]string{"action": "new", "signature": "fake"}}, 403},
	} {
		response := chatRequest(t, handler, tc.method, mattermostRoute+tc.path, tc.origin, tc.cookie, tc.bearer, tc.input)
		if response.Code != tc.status {
			t.Fatalf("%s %s returned %d, want %d: %s", tc.method, tc.path, response.Code, tc.status, response.Body)
		}
		if strings.Contains(response.Body.String(), secret) {
			t.Fatal("bot token escaped the protected settings")
		}
		if tc.status == 400 && !strings.Contains(response.Body.String(), "a public Pandbox URL") {
			t.Fatalf("wrong settings error: %s", response.Body)
		}
		if tc.status == 409 && !strings.Contains(response.Body.String(), "Save the Mattermost configuration first.") {
			t.Fatalf("wrong binding conflict: %s", response.Body)
		}
		if tc.status == 200 && tc.path == "" {
			var view mattermost.Settings
			if json.Unmarshal(response.Body.Bytes(), &view) != nil || view.PublicURL != public || view.BotUsername != "pandbox" ||
				view.AgentIdentityOverride != "not_supported" {
				t.Fatalf("wrong verified settings: %s", response.Body)
			}
		}
	}
	response := chatRequest(t, handler, http.MethodGet, mattermostRoute, public, chatOwnerCookie, "", nil)
	var view mattermost.Settings
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &view) != nil || view.BotID != "" ||
		view.BoundUserID != "" || view.BindingCodeExpiresAt != nil || view.AgentIdentityOverride != "not_checked_yet" {
		t.Fatalf("wrong settings after repeated Disconnect: %d %s", response.Code, response.Body)
	}

	request := httptest.NewRequest(http.MethodPut, mattermostRoute, strings.NewReader("{}"))
	request.Header.Set("Origin", public)
	request.Header.Set("Content-Type", "text/plain")
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: chatOwnerCookie})
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnsupportedMediaType || !strings.Contains(response.Body.String(), "unsupported_media_type") {
		t.Fatalf("unsupported settings media type: %d %s", response.Code, response.Body)
	}
}

func TestMattermostDisconnectRemovesUnreadableSavedConfiguration(t *testing.T) {
	const public = "https://pandbox.example.test"
	const id = credentials.MattermostKind + ":" + credentials.MattermostName
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	malformed, err := cipher.Seal([]byte(`{"bot_id":false}`), []byte("credential:"+auth.OwnerID+":"+id))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		data []byte
	}{
		{name: "malformed document", data: malformed},
		{name: "unreadable ciphertext", data: []byte("broken")},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &chatCredentials{record: credentials.Record{
				ID: id, OwnerID: auth.OwnerID, Kind: credentials.MattermostKind, Name: credentials.MattermostName, Ciphertext: test.data,
			}}
			owner, vault := chatServices(t, repository)
			service := mattermost.New(mattermost.Dependencies{Credentials: vault, PublicOrigin: public})
			handler := chatHandler(t, service, owner, public)
			input := mattermost.SettingsInput{ServerURL: "https://chat.example.test", BotToken: "replacement"}
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				response := chatRequest(t, handler, method, mattermostRoute, public, chatOwnerCookie, "", input)
				if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_saved_mattermost_settings"`) {
					t.Fatalf("%s returned %d: %s", method, response.Code, response.Body)
				}
			}
			response := chatRequest(t, handler, http.MethodDelete, mattermostRoute, public, chatOwnerCookie, "", nil)
			if response.Code != http.StatusNoContent || repository.record.ID != "" {
				t.Fatalf("saved version was not removed: %d %s", response.Code, response.Body)
			}
			response = chatRequest(t, handler, http.MethodGet, mattermostRoute, public, chatOwnerCookie, "", nil)
			var view mattermost.Settings
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &view) != nil ||
				view.ServerURL != "" || view.PublicURL != "" || view.BotID != "" || view.BoundUserID != "" || view.DetectedPublicURL != public {
				t.Fatalf("settings did not reset: %d %s", response.Code, response.Body)
			}
		})
	}
}
