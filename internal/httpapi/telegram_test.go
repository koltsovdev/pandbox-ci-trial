package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	telegramOrigin     = "https://v1.example.test"
	telegramRoute      = "/api/v1/integrations/telegram"
	telegramTestToken  = "1099511627776:test_secret_canary"
	telegramTestBotURL = "https://api.telegram.org/bot" + telegramTestToken
	telegramTestData   = "private_provider_data_canary"
	telegramTestBot    = `{"ok":true,"result":{"id":1099511627776,"is_bot":true,"first_name":"Pandbox","username":"test_bot","active_usernames":["test_bot"],"can_join_groups":true,"can_read_all_group_messages":true}}`
	telegramNoWebhook  = `{"ok":true,"result":{"url":"","has_custom_certificate":false,"pending_update_count":0}}`
)

func TestTelegramSettingsOwnerOnlyAndTokenWriteOnly(t *testing.T) {
	const origin, route, token = telegramOrigin, telegramRoute, telegramTestToken
	owner, vault := chatServices(t, &chatCredentials{})
	config, err := json.Marshal(credentials.TelegramConfig{BotToken: token, BotID: 1099511627776, Username: "test_bot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(t.Context(), auth.OwnerID, credentials.TelegramKind, credentials.TelegramName, config); err != nil {
		t.Fatal(err)
	}
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = owner
	cfg.PublicOrigin = origin
	cfg.Telegram = telegram.New(telegram.Dependencies{Credentials: vault})
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode string
		code int
	}{
		{"unsupported", 400},
		{"without_context", 200},
	} {
		result := chatRequest(t, handler, "PUT", route, origin, chatOwnerCookie, "", map[string]string{"status_card_mode": tc.mode})
		if result.Code != tc.code || strings.Contains(result.Body.String(), token) {
			t.Fatalf("mode-only update: HTTP %d, want %d", result.Code, tc.code)
		}
		if tc.code == 200 {
			var settings telegram.Settings
			if err := json.Unmarshal(result.Body.Bytes(), &settings); err != nil || string(settings.StatusCardMode) != tc.mode || settings.BotUsername != "test_bot" {
				t.Fatalf("mode-only update lost bot settings: %+v, %v", settings, err)
			}
		}
	}
	for _, c := range []struct {
		method, suffix, origin, cookie, bearer string
		status                                 int
	}{
		{"GET", "", "", "", "", 401},
		{"GET", "", origin, "", "service", 400},
		{"PUT", "", origin, "", "service", 403},
		{"POST", "/binding-code", origin, "", "service", 403},
		{"DELETE", "", "https://elsewhere.example", chatOwnerCookie, "", 403},
		{"GET", "", origin, chatOwnerCookie, "", 200},
		{"POST", "/binding-code", origin, chatOwnerCookie, "", 409}, // polling has not begun
		{"DELETE", "", origin, chatOwnerCookie, "", 204},
		{"GET", "", origin, chatOwnerCookie, "", 200},
	} {
		result := chatRequest(t, handler, c.method, route+c.suffix, c.origin, c.cookie, c.bearer, nil)
		if result.Code != c.status || strings.Contains(result.Body.String(), token) {
			t.Fatalf("%s %s returned %d, want %d, or exposed the credential", c.method, c.suffix, result.Code, c.status)
		}
		if c.status == 200 && result.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("owner read was cacheable")
		}
	}
}

type telegramSettingsTransport func(*http.Request) (*http.Response, error)

func (f telegramSettingsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type telegramSettingsStore struct {
	chatCredentials
	readErr, saveErr error
	reads, writes    int
}

func (s *telegramSettingsStore) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	s.reads++
	if s.readErr != nil {
		return credentials.Record{}, s.readErr
	}
	return s.chatCredentials.CredentialByID(ctx, id)
}

func (s *telegramSettingsStore) UpsertCredential(ctx context.Context, record credentials.Record) error {
	s.writes++
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.chatCredentials.UpsertCredential(ctx, record)
}

func telegramSettingsHandler(t *testing.T, store credentials.Repository, transport http.RoundTripper, log io.Writer) http.Handler {
	t.Helper()
	owner, vault := chatServices(t, store)
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = owner
	cfg.PublicOrigin = telegramOrigin
	cfg.Telegram = telegram.New(telegram.Dependencies{Credentials: vault, HTTPTransport: transport})
	cfg.Logger = slog.New(slog.NewJSONHandler(log, nil))
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func telegramResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func telegramSuccessResponse(method string) *http.Response {
	if method == "getMe" {
		return telegramResponse(http.StatusOK, telegramTestBot)
	}
	return telegramResponse(http.StatusOK, telegramNoWebhook)
}

func requireTelegramDiagnostics(t *testing.T, logs *bytes.Buffer, response *httptest.ResponseRecorder, stage, class string, upstream int) {
	t.Helper()
	for _, canary := range []string{telegramTestToken, "https://api.telegram.org", telegramTestData} {
		if strings.Contains(logs.String(), canary) || strings.Contains(response.Body.String(), canary) {
			t.Fatal("Telegram request exposed private data")
		}
	}
	var match map[string]any
	decoder := json.NewDecoder(logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == "telegram_configure_failed" {
			if match != nil {
				t.Fatal("Telegram request logged more than one failure")
			}
			match = event
		}
	}
	if stage == "" {
		if match != nil {
			t.Fatalf("successful request logged a failure: %v", match)
		}
		return
	}
	id := response.Header().Get("X-Request-ID")
	duration, hasDuration := match["duration_ms"].(float64)
	if id == "" || match["request_id"] != id || match["stage"] != stage || match["error_class"] != class || !hasDuration || duration < 0 {
		t.Fatalf("wrong diagnostic for %s %s: %v", stage, class, match)
	}
	if status, exists := match["upstream_status"]; upstream == 0 && exists || upstream != 0 && status != float64(upstream) {
		t.Fatalf("upstream status = %v, want %d (zero means omitted)", status, upstream)
	}
}

func requireTelegramError(t *testing.T, response *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string
			Message string
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not a JSON error: HTTP %d: %v", response.Code, err)
	}
	if response.Code != status || body.Error.Code != code || body.Error.Message != message {
		t.Fatalf("HTTP %d %s %q, want %d %s %q", response.Code, body.Error.Code, body.Error.Message, status, code, message)
	}
}

func TestTelegramConfigureUpstreamDiagnostics(t *testing.T) {
	const (
		unreachable = "Pandbox could not reach Telegram. Try again shortly."
		unverified  = "Pandbox could not verify the Telegram bot. Try again."
		rateLimited = "Telegram is temporarily unavailable. Try again shortly."
	)
	for _, tc := range []struct {
		name, method, class, message string
		upstream, status             int
		body                         string
		err                          error
	}{
		{
			name: "DNS with wrapped URLs", method: "getMe", class: "dns", message: unreachable,
			err: fmt.Errorf("request for %s: %w", telegramTestToken, &url.Error{
				Op: "Post", URL: telegramTestBotURL + "/getMe",
				Err: &net.DNSError{Err: telegramTestData, Name: "api.telegram.org"},
			}),
		},
		{name: "connection refused", method: "getMe", class: "connect", message: unreachable, err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{name: "TLS error", method: "getMe", class: "tls", message: unreachable, err: tls.RecordHeaderError{Msg: telegramTestData}},
		{name: "proxy connection failed", method: "getMe", class: "transport", message: unreachable, err: errors.New(telegramTestData)},
		{name: "timed out verifying webhook", method: "getWebhookInfo", class: "timeout", message: unreachable, err: context.DeadlineExceeded},
		{name: "canceled", method: "getWebhookInfo", class: "canceled", message: unverified, err: context.Canceled},
		{name: "interrupted body", method: "getWebhookInfo", class: "response_read", message: unreachable, upstream: 200, err: io.ErrUnexpectedEOF},
		{name: "upstream server error", method: "getMe", class: "upstream_status", message: unverified, upstream: 502, body: telegramTestData},
		{name: "redirect", method: "getMe", class: "upstream_status", message: unverified, upstream: 302},
		{name: "proxy authentication error", method: "getMe", class: "malformed_response", message: unverified, upstream: 401, body: telegramTestData},
		{name: "truncated envelope", method: "getWebhookInfo", class: "malformed_response", message: unverified, upstream: 200, body: `{"ok":true,"result":`},
		{name: "wrong result type", method: "getWebhookInfo", class: "malformed_response", message: unverified, upstream: 200, body: `{"ok":true,"result":{"url":5}}`},
		{name: "webhook URL missing", method: "getWebhookInfo", class: "malformed_response", message: unverified, upstream: 200, body: `{"ok":true,"result":{"pending_update_count":0}}`},
		{name: "webhook URL null", method: "getWebhookInfo", class: "malformed_response", message: unverified, upstream: 200, body: `{"ok":true,"result":{"url":null}}`},
		{name: "bare HTTP rate limit", method: "getMe", class: "rate_limited", message: rateLimited, upstream: 429, body: telegramTestData},
		{name: "Telegram rate limit", method: "getWebhookInfo", class: "rate_limited", message: rateLimited, upstream: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`},
		{name: "Telegram rate limit with HTTP 200", method: "getWebhookInfo", class: "rate_limited", message: rateLimited, upstream: 200, body: `{"ok":false,"error_code":429}`},
		{
			name: "Telegram refused the token", method: "getMe", class: "refused", message: "Could not verify the Telegram bot.",
			upstream: 401, status: 400, body: `{"ok":false,"error_code":401,"description":"` + telegramTestData + `"}`,
		},
		{
			name: "invalid bot", method: "getMe", class: "invalid_bot", message: "Could not verify the Telegram bot.",
			upstream: 200, status: 400, body: `{"ok":true,"result":{"id":10,"is_bot":false,"username":"test_bot"}}`,
		},
		{
			name: "webhook configured", method: "getWebhookInfo", class: "webhook_configured", message: "the Telegram bot is configured for a webhook.",
			upstream: 200, status: 409, body: `{"ok":true,"result":{"url":"https://example.test/` + telegramTestData + `"}}`,
		},
		{name: "verified and saved", status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			transport := telegramSettingsTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				method, ok := strings.CutPrefix(r.URL.String(), telegramTestBotURL+"/")
				data, err := io.ReadAll(r.Body)
				if !ok || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || err != nil || string(data) != "{}" {
					t.Fatal("verification request has the wrong method, URL, content type, or body")
				}
				calls = append(calls, method)
				if method != tc.method {
					return telegramSuccessResponse(method), nil
				}
				if tc.upstream == 0 {
					return nil, tc.err
				}
				response := telegramResponse(tc.upstream, tc.body)
				if tc.err != nil {
					response.Body = io.NopCloser(iotest.ErrReader(tc.err))
				}
				if tc.upstream == 302 {
					response.Header.Set("Location", "https://example.test/"+telegramTestData)
				}
				return response, nil
			})
			var logs bytes.Buffer
			store := &telegramSettingsStore{}
			handler := telegramSettingsHandler(t, store, transport, &logs)
			response := chatRequest(t, handler, "PUT", telegramRoute, telegramOrigin, chatOwnerCookie, "", map[string]string{"bot_token": telegramTestToken})
			stage := map[string]string{"getMe": "get_me", "getWebhookInfo": "get_webhook_info"}[tc.method]
			requireTelegramDiagnostics(t, &logs, response, stage, tc.class, tc.upstream)
			wantCalls := "getMe,getWebhookInfo"
			if tc.method == "getMe" {
				wantCalls = "getMe"
			}
			if strings.Join(calls, ",") != wantCalls {
				t.Fatalf("verification called %v, want %s", calls, wantCalls)
			}
			switch tc.status {
			case 200:
				var view telegram.Settings
				if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &view) != nil ||
					view.BotID != "1099511627776" || view.BotUsername != "test_bot" || !view.PrivacyOff ||
					store.reads != 1 || store.writes != 1 || store.record.Kind != credentials.TelegramKind {
					t.Fatalf("verification did not save the expected settings: %d %s", response.Code, response.Body)
				}
			case 400:
				requireTelegramError(t, response, 400, "telegram_verification_failed", tc.message)
			case 409:
				requireTelegramError(t, response, 409, "telegram_configuration_conflict", tc.message)
			default:
				requireTelegramError(t, response, 503, "telegram_unavailable", tc.message)
			}
			if tc.status != 200 && (store.reads != 0 || store.writes != 0) {
				t.Fatalf("failed verification accessed the credential: %d reads, %d writes", store.reads, store.writes)
			}
		})
	}
}

func TestTelegramConfigureCredentialDiagnostics(t *testing.T) {
	privateErr := errors.New(telegramTestBotURL + " " + telegramTestData)
	for _, tc := range []struct {
		name, class      string
		readErr, saveErr error
		unreadable       bool
	}{
		{name: "read error", class: "credential_store", readErr: privateErr},
		{name: "store deadline", class: "timeout", readErr: fmt.Errorf("%s: %w", telegramTestData, context.DeadlineExceeded)},
		{name: "unreadable credential", class: "unreadable_credentials", unreadable: true},
		{name: "save error", class: "credential_store", saveErr: privateErr},
		{name: "invalid credential", class: "invalid_credentials", saveErr: credentials.ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &telegramSettingsStore{readErr: tc.readErr, saveErr: tc.saveErr}
			if tc.unreadable {
				store.record = credentials.Record{
					ID: "telegram:integration", OwnerID: auth.OwnerID, Kind: credentials.TelegramKind,
					Name: credentials.TelegramName, Ciphertext: []byte("broken"),
				}
			}
			var logs bytes.Buffer
			var calls []string
			handler := telegramSettingsHandler(t, store, telegramSettingsTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				method := strings.TrimPrefix(r.URL.String(), telegramTestBotURL+"/")
				calls = append(calls, method)
				return telegramSuccessResponse(method), nil
			}), &logs)
			response := chatRequest(t, handler, "PUT", telegramRoute, telegramOrigin, chatOwnerCookie, "", map[string]string{"bot_token": telegramTestToken})
			stage, message, writes := "config_read", "Pandbox could not load the saved Telegram settings. Try again.", 0
			if tc.saveErr != nil {
				stage, message, writes = "config_save", "Pandbox could not save the Telegram settings. Try again.", 1
			}
			requireTelegramDiagnostics(t, &logs, response, stage, tc.class, 0)
			requireTelegramError(t, response, 503, "telegram_unavailable", message)
			if strings.Join(calls, ",") != "getMe,getWebhookInfo" || store.reads != 1 || store.writes != writes {
				t.Fatalf("calls = %v, read %d times, wrote %d times", calls, store.reads, store.writes)
			}
		})
	}
}

func TestTelegramStatusCardSaveLogsOneFailureAfterCheckingTheStoredMode(t *testing.T) {
	store := &telegramSettingsStore{}
	_, vault := chatServices(t, store)
	saved, err := json.Marshal(credentials.TelegramConfig{BotToken: telegramTestToken, BotID: 1099511627776, Username: "test_bot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(t.Context(), auth.OwnerID, credentials.TelegramKind, credentials.TelegramName, saved); err != nil {
		t.Fatal(err)
	}
	store.writes = 0
	store.saveErr = errors.New(telegramTestData)
	var logs bytes.Buffer
	handler := telegramSettingsHandler(t, store, telegramSettingsTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("status card update must not verify the bot")
		return nil, nil
	}), &logs)
	response := chatRequest(t, handler, "PUT", telegramRoute, telegramOrigin, chatOwnerCookie, "", map[string]string{"status_card_mode": "without_context"})
	requireTelegramDiagnostics(t, &logs, response, "config_save", "credential_store", 0)
	requireTelegramError(t, response, 503, "telegram_unavailable", "Pandbox could not save the Telegram settings. Try again.")
	if store.reads != 2 || store.writes != 1 {
		t.Fatalf("expected a single write with a confirmation read, got %d reads and %d writes", store.reads, store.writes)
	}
}

type telegramBindingStore struct{ chatCredentials }

func (s *telegramBindingStore) ReplaceCredentialVersion(_ context.Context, next credentials.Record, prior []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !bytes.Equal(s.record.Ciphertext, prior) {
		return false, nil
	}
	s.record = next
	return true, nil
}

type telegramBindingLinks struct{ telegram.Links }

func (telegramBindingLinks) TelegramLinks(context.Context, string, int64) ([]telegram.Link, error) {
	return nil, nil
}

func (telegramBindingLinks) TelegramLink(context.Context, string, int64, int64) (telegram.Link, error) {
	return telegram.Link{}, telegram.ErrNoLink
}

func TestTelegramBindingWaitsForPollingAndLinksFromDirectMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const binding = telegramRoute + "/binding-code"
		ctx, cancel := context.WithCancel(t.Context())
		bootstrapped := make(chan struct{})
		type directMessage struct {
			value  string
			sentAt int64
		}
		inbound := make(chan directMessage)
		pollConflict := make(chan struct{})
		pollTimeout := make(chan struct{})
		updateID := 6
		var service *telegram.Service
		var confirmationCount int
		transport := telegramSettingsTransport(func(r *http.Request) (*http.Response, error) {
			method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
			if method == "setMyCommands" || method == "deleteMyCommands" {
				return telegramResponse(http.StatusOK, `{"ok":true,"result":true}`), nil
			}
			if method == "sendMessage" {
				var dm struct {
					ChatID int64  `json:"chat_id"`
					Text   string `json:"text"`
				}
				if json.NewDecoder(r.Body).Decode(&dm) != nil || dm.ChatID != 123 ||
					dm.Text != "Pandbox is linked to your account." {
					t.Error("invalid confirmation DM")
				}
				settings, err := service.Settings(r.Context(), auth.OwnerID)
				if err != nil || settings.BoundUserID != "123" {
					t.Error("DM confirmation preceded the durable binding")
				}
				confirmationCount++
				return telegramResponse(http.StatusOK, `{"ok":true,"result":{"message_id":99,"chat":{"id":123,"type":"private"}}}`), nil
			}
			if method != "getUpdates" {
				return telegramSuccessResponse(method), nil
			}
			var input struct {
				Timeout int `json:"timeout"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				return nil, err
			}
			if input.Timeout == 0 {
				select {
				case <-bootstrapped:
					return telegramResponse(http.StatusOK, `{"ok":true,"result":[]}`), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			select {
			case <-pollTimeout:
				return nil, context.DeadlineExceeded
			case <-pollConflict:
				return telegramResponse(http.StatusConflict, `{"ok":false,"error_code":409,"description":"Conflict"}`), nil
			case message := <-inbound:
				updateID++
				body := fmt.Sprintf(`{"ok":true,"result":[{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"id":123,"type":"private"},"from":{"id":123},"text":%q}}]}`, updateID, updateID, message.sentAt, message.value)
				return telegramResponse(http.StatusOK, body), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		store := &telegramBindingStore{}
		owner, vault := chatServices(t, store)
		cfg := readyHandlerConfig(NewReadiness(), "")
		cfg.Auth, cfg.PublicOrigin, cfg.Logger = owner, telegramOrigin, logger
		cfg.Telegram = telegram.New(telegram.Dependencies{
			Credentials: vault, Links: telegramBindingLinks{}, Logger: logger, HTTPTransport: transport,
		})
		service = cfg.Telegram
		handler, err := NewHandler(cfg)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			cfg.Telegram.Run(ctx, auth.OwnerID)
		}()
		defer func() { cancel(); <-done }()
		request := func(method, route string, input any) *httptest.ResponseRecorder {
			return chatRequest(t, handler, method, route, telegramOrigin, chatOwnerCookie, "", input)
		}
		readSettings := func(response *httptest.ResponseRecorder) telegram.Settings {
			t.Helper()
			var settings telegram.Settings
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &settings) != nil {
				t.Fatalf("settings returned HTTP %d or invalid JSON", response.Code)
			}
			return settings
		}
		noBot := request("POST", binding, nil)
		if noBot.Code != http.StatusConflict {
			t.Fatalf("unconfigured issue returned HTTP %d", noBot.Code)
		}
		settings := readSettings(request("PUT", telegramRoute, map[string]string{"bot_token": telegramTestToken}))
		synctest.Wait()
		if settings.BotID == "" || settings.Polling || settings.TokenLastUsedAt != nil {
			t.Fatalf("verification confused with successful polling: %+v", settings)
		}
		early := request("POST", binding, nil)
		requireTelegramError(t, early, http.StatusConflict, "telegram_configuration_conflict",
			"Telegram is not yet receiving updates. Check the bot status and try again.")
		close(bootstrapped)
		synctest.Wait()
		settings = readSettings(request("GET", telegramRoute, nil))
		if !settings.Polling || settings.TokenLastUsedAt == nil || !settings.TokenLastUsedAt.Equal(time.Now()) {
			t.Fatalf("successful poll did not expose readiness and last use: %+v", settings)
		}
		time.Sleep(137 * time.Millisecond)
		issued := request("POST", binding, nil)
		var code chatintegrations.Code
		if issued.Code != http.StatusOK || json.Unmarshal(issued.Body.Bytes(), &code) != nil ||
			!chatintegrations.IsBindingCode(code.Value) {
			t.Fatalf("issue after polling returned HTTP %d or invalid code", issued.Code)
		}
		settings = readSettings(request("GET", telegramRoute, nil))
		if settings.BindingCodeExpiresAt == nil || !settings.BindingCodeExpiresAt.Equal(code.ExpiresAt) {
			t.Fatal("settings did not report the live binding code")
		}
		// The retained Telegram messages predate issue. They cannot link or
		// consume the budget, including when the old digits match by chance.
		oldAt := time.Now().Add(-time.Second).Unix()
		inbound <- directMessage{value: code.Value, sentAt: oldAt}
		wrong := "999999"
		if wrong == code.Value {
			wrong = "000000"
		}
		for range 5 {
			inbound <- directMessage{value: wrong, sentAt: oldAt}
		}
		synctest.Wait()
		settings = readSettings(request("GET", telegramRoute, nil))
		if settings.BoundUserID != "" || settings.BindingCodeExpiresAt == nil || confirmationCount != 0 {
			t.Fatal("retained updates affected the newly issued challenge")
		}
		// Telegram carries whole seconds, including a DM sent immediately
		// after generating the code.
		inbound <- directMessage{value: code.Value[:3] + "-" + code.Value[3:], sentAt: time.Now().Unix()}
		synctest.Wait()
		settings = readSettings(request("GET", telegramRoute, nil))
		if settings.BoundUserID != "123" || settings.BindingCodeExpiresAt != nil {
			t.Fatalf("direct message failed to persist the owner binding: %+v", settings)
		}
		if confirmationCount != 1 {
			t.Fatalf("got %d private confirmations, want one", confirmationCount)
		}
		bound := request("POST", binding, nil)
		if bound.Code != http.StatusConflict {
			t.Fatalf("issue after binding returned HTTP %d", bound.Code)
		}
		pollTimeout <- struct{}{}
		pollConflict <- struct{}{}
		synctest.Wait()
		settings = readSettings(request("GET", telegramRoute, nil))
		if settings.Polling || !strings.Contains(settings.PollProblem, "Another poller or webhook") {
			t.Fatalf("a 409 did not pause polling: %+v", settings)
		}
		prior, _ := store.CredentialByID(t.Context(), credentials.TelegramKind+":"+credentials.TelegramName)
		retry := telegramRoute + "/retry"
		if forbidden := chatRequest(t, handler, "POST", retry, "https://cross-origin.example", chatOwnerCookie, "", nil); forbidden.Code != http.StatusForbidden {
			t.Fatalf("retry from another origin returned HTTP %d", forbidden.Code)
		}
		readSettings(request("POST", retry, nil))
		synctest.Wait()
		settings = readSettings(request("GET", telegramRoute, nil))
		after, _ := store.CredentialByID(t.Context(), prior.ID)
		if !settings.Polling || settings.PollProblem != "" || settings.BoundUserID != "123" ||
			len(prior.Ciphertext) == 0 || !bytes.Equal(prior.Ciphertext, after.Ciphertext) {
			t.Fatalf("retry failed to recover polling with the saved binding: %+v", settings)
		}
		cancel()
		<-done

		for _, secret := range []string{telegramTestToken, telegramTestBotURL, code.Value, code.Value[:3] + "-" + code.Value[3:]} {
			if strings.Contains(logs.String(), secret) {
				t.Fatal("Telegram binding log exposed a credential or code")
			}
		}
		want := map[string]string{
			noBot.Header().Get("X-Request-ID"):  "not_configured",
			early.Header().Get("X-Request-ID"):  "not_polling",
			issued.Header().Get("X-Request-ID"): "issued",
			bound.Header().Get("X-Request-ID"):  "already_bound",
		}
		redeemed := map[string]int{"linked": 1, "before_issuance": 6}
		var received, confirmed int
		var transient, stopped int
		decoder := json.NewDecoder(&logs)
		for decoder.More() {
			var event map[string]any
			if err := decoder.Decode(&event); err != nil {
				t.Fatal(err)
			}
			switch event["event"] {
			case "telegram_binding_code_issue":
				id, _ := event["request_id"].(string)
				if id == "" || event["outcome"] != want[id] {
					t.Fatalf("unexpected issue outcome %v for request %q", event["outcome"], id)
				}
				delete(want, id)
			case "telegram_binding_ingress":
				if event["disposition"] == "redeem" && event["code_shaped"] == true && event["reached_redeem"] == true &&
					event["invalid_sender"] == false && event["dm_received_count"] == float64(1) {
					received++
				}
			case "telegram_poll_failed":
				if event["error_class"] == "timeout" {
					transient++
				} else {
					t.Fatal("a terminal refusal bypassed the transient log cap")
				}
			case "telegram_poll_stopped":
				if event["error_class"] == "refused" && event["upstream_status"] == float64(409) {
					stopped++
				}
			case "telegram_binding_confirmation":
				if event["outcome"] == "sent" {
					confirmed++
				}
			case "telegram_binding_code_redeem":
				outcome, _ := event["outcome"].(string)
				if redeemed[outcome] == 0 {
					t.Fatalf("unexpected redeem outcome %v", outcome)
				}
				redeemed[outcome]--
				if redeemed[outcome] == 0 {
					delete(redeemed, outcome)
				}
			}
		}
		if len(want) != 0 || len(redeemed) != 0 || received != 7 || confirmed != 1 || transient != 1 || stopped != 1 {
			t.Fatalf("binding logs: missing issue %v, missing redeem %v, ingress %d, confirmations %d, timeouts %d, terminal refuses %d",
				want, redeemed, received, confirmed, transient, stopped)
		}
	})
}
