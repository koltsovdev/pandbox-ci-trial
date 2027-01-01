package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const (
	mattermostPath = "/api/v1/integrations/mattermost"
	telegramPath   = "/api/v1/integrations/telegram"
)

// botRecords stores the saved bots and how they write; err fails every write.
type botRecords struct {
	*failingCredentials
	prefs map[installation.ChatProvider]installation.ChatPresentationPatch
}

func (r *botRecords) DeleteCredentialVersion(ctx context.Context, owner, id string, ciphertext []byte) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	if !bytes.Equal(r.records[id].Ciphertext, ciphertext) {
		return false, nil
	}
	return true, r.DeleteCredential(ctx, owner, id)
}
func (r *botRecords) LoadChatPresentation(_ context.Context, _ string, provider installation.ChatProvider) (installation.ChatPresentation, error) {
	return r.prefs[provider].Effective(provider), nil
}
func (r *botRecords) SaveChatPresentation(_ context.Context, _ string, provider installation.ChatProvider, patch installation.ChatPresentationPatch) (installation.ChatPresentation, error) {
	if r.err != nil {
		return installation.ChatPresentation{}, r.err
	}
	saved := r.prefs[provider]
	if patch.AuthorDisplay != "" {
		saved.AuthorDisplay = patch.AuthorDisplay
	}
	if patch.ThinkingDetails != nil {
		saved.ThinkingDetails = patch.ThinkingDetails
	}
	if patch.DisabledMessageSources != nil {
		saved.DisabledMessageSources = patch.DisabledMessageSources
	}
	r.writes++
	r.prefs[provider] = saved
	return saved.Effective(provider), nil
}

type messengerFixture struct {
	*mobileHTTPFixture
	t     *testing.T
	store *botRecords
	vault *credentials.Service
	logs  bytes.Buffer
	token string
	phone *workspace.Subscription
}

var (
	savedMattermost = credentials.MattermostConfig{ServerURL: "https://chat.example", PublicURL: "https://pandbox.example", BotID: "SECRET-bot",
		BotUsername: "pandbox", BotToken: "SECRET-token", BoundUserID: "SECRET-owner", ChannelHeaderMode: credentials.ChannelHeaderOff, WizardMessenger: "project"}
	savedTelegram = credentials.TelegramConfig{BotID: 1099511627776, Username: "pandbox_bot", BotToken: "1099511627776:SECRET_token", BoundUserID: 987654321, BoundAt: 1, PrivacyOff: true}
)

// newMessengerFixture runs inside a synctest bubble. Neither bot runs, so
// nothing may ask Mattermost or Telegram, except that a disconnection clears
// the commands of the Telegram bot.
func newMessengerFixture(t *testing.T) *messengerFixture {
	t.Helper()
	manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	m := &messengerFixture{t: t, store: &botRecords{failingCredentials: &failingCredentials{credentialRecords: &credentialRecords{records: map[string]credentials.Record{}}},
		prefs: map[installation.ChatProvider]installation.ChatPresentationPatch{}}}
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if m.vault, err = credentials.NewService(m.store, cipher); err != nil {
		t.Fatal(err)
	}
	m.vault.SetKindNotifier(func(owner, _ string) { manager.NotifySettings(owner, workspace.SettingsMessengers) })
	changed := func() { manager.NotifySettingsLater(auth.OwnerID, workspace.SettingsMessengers) }
	transport := http.DefaultTransport
	http.DefaultTransport = providerAnswer(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/deleteMyCommands") {
			t.Errorf("a request to %s", r.URL.Host)
		}
		return nil, errors.New("not expected")
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
	m.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Workspace, cfg.Logger = manager, slog.New(slog.NewJSONHandler(&m.logs, nil))
		cfg.Mattermost = mattermost.New(mattermost.Dependencies{Credentials: m.vault, Presentation: m.store, SettingsChanged: changed})
		cfg.Telegram = telegram.New(telegram.Dependencies{Credentials: m.vault, Presentation: m.store, SettingsChanged: changed, HTTPTransport: http.DefaultTransport})
	})
	m.token = m.signIn()
	if m.phone, err = manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(m.token)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.phone.Close)
	m.connect()
	return m
}

// connect saves both bots and forgets the traces.
func (m *messengerFixture) connect() {
	m.t.Helper()
	for kind, config := range map[string]any{credentials.MattermostKind: savedMattermost, credentials.TelegramKind: savedTelegram} {
		raw, err := json.Marshal(config)
		if err == nil {
			_, err = m.vault.Put(m.t.Context(), auth.OwnerID, kind, map[string]string{credentials.MattermostKind: credentials.MattermostName, credentials.TelegramKind: credentials.TelegramName}[kind], raw)
		}
		if err != nil {
			m.t.Fatal(err)
		}
	}
	m.heard()
	m.logs.Reset()
	m.store.writes = 0
}

func (m *messengerFixture) device(method, path, body string) *httptest.ResponseRecorder {
	result := m.serve(withBearer(jsonRequest(method, path, json.RawMessage(body)), m.token))
	if strings.Contains(result.Body.String(), "SECRET") || strings.Contains(result.Body.String(), "1099511627776") || strings.Contains(result.Body.String(), "987654321") {
		m.t.Fatalf("%s %s told %s", method, path, result.Body)
	}
	return result
}

// heard counts the events up to the next heartbeat.
func (m *messengerFixture) heard() int {
	m.t.Helper()
	time.Sleep(6 * time.Second)
	synctest.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count := 0
	for {
		frame, err := m.phone.NextFrame(ctx)
		if err != nil {
			return count
		}
		var got deviceFrame
		if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
			if got.ID != "messengers" {
				m.t.Fatalf("an event of %q", got.ID)
			}
			count++
		}
	}
}

func (m *messengerFixture) saved(kind string, config any) {
	m.t.Helper()
	raw, err := m.vault.Get(m.t.Context(), auth.OwnerID, kind, map[string]string{credentials.MattermostKind: credentials.MattermostName, credentials.TelegramKind: credentials.TelegramName}[kind])
	if err != nil || json.Unmarshal(raw, config) != nil {
		m.t.Fatalf("saved %s = %s (%v)", kind, raw, err)
	}
}

// botChanges are the changes a device makes: what it answers, and the value
// the journal keeps.
var botChanges = []struct {
	method, path, body string
	status             int
	answer, value      string
}{
	{"PUT", mattermostPath, `{"channel_header_mode":"full","public_url":null}`, 200, `"channel_header_mode":"full"`, `{"channel_header_mode":"full"}`},
	{"PUT", telegramPath, `{"status_card_mode":"without_context"}`, 200, `"status_card_mode":"without_context"`, `{"status_card_mode":"without_context"}`},
	{"PATCH", mattermostPath + "/presentation", `{"disabled_message_sources":["tools","system"],"author_display":null}`, 200,
		`{"author_display":"automatic","disabled_message_sources":["tools","system"]}`, `{"disabled_message_sources":["tools","system"]}`},
	{"PATCH", telegramPath + "/presentation", `{"thinking_details":false,"author_display":"bot_only"}`, 200,
		`{"author_display":"bot_only","thinking_details":false,"disabled_message_sources":[]}`, `{"thinking_details":false,"author_display":"bot_only"}`},
	{"DELETE", mattermostPath, ``, 204, ``, ``},
	{"DELETE", telegramPath, ``, 204, ``, ``},
}

func TestMobileMessengers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMessengerFixture(t)
		wantView := func(path, want string) {
			t.Helper()
			var got, expected map[string]any
			result := m.device(http.MethodGet, path, "null")
			if json.Unmarshal(result.Body.Bytes(), &got) != nil || json.Unmarshal([]byte(want), &expected) != nil || result.Code != http.StatusOK || !reflect.DeepEqual(got, expected) {
				t.Fatalf("%s = %d %s, want %s", path, result.Code, result.Body, want)
			}
		}
		wantView(mattermostPath, `{"configured":true,"owner_linked":true,"server_url":"https://chat.example","public_url":"https://pandbox.example","bot_username":"pandbox",
			"channel_header_mode":"off","agent_identity_override":"not_checked_yet","presentation":{"author_display":"automatic","disabled_message_sources":[]}}`)
		wantView(telegramPath, `{"configured":true,"owner_linked":true,"bot_username":"pandbox_bot","polling":false,"privacy_off":true,"status_card_mode":"off",
			"status_card_pin_unavailable":false,"presentation":{"author_display":"line","thinking_details":true,"disabled_message_sources":[]}}`)

		// A retry of a bot that receives updates changes nothing.
		if result := m.device(http.MethodPost, telegramPath+"/retry", ``); result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"configured":true,"owner_linked":true`) || m.heard() != 0 {
			t.Fatalf("retry = %d %s", result.Code, result.Body)
		}
		changes(t, &m.logs)
		for _, change := range botChanges {
			result := m.device(change.method, change.path, change.body)
			if result.Code != change.status || !strings.Contains(result.Body.String(), change.answer) {
				t.Fatalf("%s %s = %d %s", change.method, change.path, result.Code, result.Body)
			}
			if got := m.heard(); got != 1 {
				t.Fatalf("%s %s sent %d events", change.method, change.path, got)
			}
			if strings.Contains(m.logs.String(), "SECRET") || strings.Contains(m.logs.String(), "chat.example") {
				t.Fatalf("%s %s logged %s", change.method, change.path, &m.logs)
			}
			lines := changes(t, &m.logs)
			value := ""
			if len(lines) == 1 && lines[0]["new_value"] != nil {
				value = lines[0]["new_value"].(string)
			}
			if len(lines) != 1 || lines[0]["action"] != change.method+" "+change.path || lines[0]["device_id"] != deviceID(m.token) || lines[0]["outcome"] != nil || value != change.value {
				t.Fatalf("%s %s left %v", change.method, change.path, lines)
			}
			// Only the mode of a saved bot changes.
			if change.method == http.MethodPut && change.path == mattermostPath {
				want := savedMattermost
				want.ChannelHeaderMode = credentials.ChannelHeaderFull
				var got credentials.MattermostConfig
				if m.saved(credentials.MattermostKind, &got); got != want {
					t.Fatalf("saved %+v, want %+v", got, want)
				}
			} else if change.method == http.MethodPut {
				want := savedTelegram
				want.StatusCardMode = credentials.ChannelHeaderWithoutContext
				var got credentials.TelegramConfig
				if m.saved(credentials.TelegramKind, &got); got != want {
					t.Fatalf("saved %+v, want %+v", got, want)
				}
			}
		}
		if len(m.store.records) != 0 {
			t.Fatalf("a disconnected bot stayed: %v", m.store.records)
		}

		// The next part of the presentation leaves the former alone, and an empty list hides nothing.
		for _, step := range [][2]string{
			{`{"author_display":"line"}`, `{"author_display":"line","disabled_message_sources":["tools","system"]}`},
			{`{"disabled_message_sources":[]}`, `{"author_display":"line","disabled_message_sources":[]}`},
		} {
			if result := m.device(http.MethodPatch, mattermostPath+"/presentation", step[0]); strings.TrimSpace(result.Body.String()) != step[1] {
				t.Fatalf("%s = %s", step[0], result.Body)
			}
		}
		// Without a bot there is no mode to change and nothing to retry.
		wantError(t, m.device(http.MethodPut, mattermostPath, `{"channel_header_mode":"full"}`), http.StatusConflict, "mattermost_binding_unavailable")
		wantError(t, m.device(http.MethodPut, telegramPath, `{"status_card_mode":"full"}`), http.StatusConflict, "telegram_configuration_conflict")
		wantError(t, m.device(http.MethodPost, telegramPath+"/retry", ``), http.StatusConflict, "telegram_configuration_conflict")
		wantView(mattermostPath, `{"configured":false,"owner_linked":false,"server_url":"","public_url":"","bot_username":"","channel_header_mode":"off",
			"agent_identity_override":"not_checked_yet","presentation":{"author_display":"line","disabled_message_sources":[]}}`)
	})
}

func TestMobileMessengerRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMessengerFixture(t)
		before := maps.Clone(m.store.records)
		for _, test := range []struct {
			method, path, body string
			status             int
			code               string
		}{
			{"PUT", mattermostPath, `{"channel_header_mode":"full","bot_token":"x"}`, 403, "mobile_option_forbidden"},
			{"PUT", mattermostPath, `{"channel_header_mode":"full","server_url":""}`, 403, "mobile_option_forbidden"},
			{"PUT", mattermostPath, `{"channel_header_mode":"full","public_url":"https://other.example"}`, 403, "mobile_option_forbidden"},
			{"PUT", mattermostPath, `{}`, 400, "invalid_mattermost_settings"},
			{"PUT", mattermostPath, `{"channel_header_mode":null}`, 400, "invalid_mattermost_settings"},
			{"PUT", mattermostPath, `{"channel_header_mode":"SECRET"}`, 400, "invalid_mattermost_settings"},
			{"PUT", telegramPath, `{"status_card_mode":"full","bot_token":""}`, 403, "mobile_option_forbidden"},
			{"PUT", telegramPath, `{}`, 400, "invalid_telegram_settings"},
			{"PUT", telegramPath, `{"status_card_mode":"SECRET"}`, 400, "invalid_telegram_settings"},
			{"PATCH", mattermostPath + "/presentation", `{}`, 400, "invalid_mattermost_presentation"},
			{"PATCH", mattermostPath + "/presentation", `{"disabled_message_sources":null}`, 400, "invalid_mattermost_presentation"},
			{"PATCH", mattermostPath + "/presentation", `{"thinking_details":true}`, 400, "invalid_mattermost_presentation"},
			{"PATCH", telegramPath + "/presentation", `{"author_display":"automatic"}`, 400, "invalid_telegram_presentation"},
			{"PATCH", telegramPath + "/presentation", `{"disabled_message_sources":["SECRET"]}`, 400, "invalid_json"},
			{"POST", mattermostPath + "/binding-code", `{}`, 403, "mobile_route_forbidden"},
			{"POST", telegramPath + "/binding-code", `{}`, 403, "mobile_route_forbidden"},
		} {
			wantError(t, m.device(test.method, test.path, test.body), test.status, test.code)
			if m.store.writes != 0 || len(m.store.prefs) != 0 || !reflect.DeepEqual(before, m.store.records) {
				t.Fatalf("%s %s %s wrote", test.method, test.path, test.body)
			}
			if lines := changes(t, &m.logs); len(lines) != 0 {
				t.Fatalf("%s %s %s left %v", test.method, test.path, test.body, lines)
			}
		}
		if got := m.heard(); got != 0 {
			t.Fatalf("refusals sent %d events", got)
		}
	})
}

// A lost answer is one event, also of a disconnection that reads the bot
// again. A device revoked after the gate admitted it changes nothing.
func TestMobileMessengerWritesThatFail(t *testing.T) {
	lost := &writeoutcome.UnconfirmedError{Err: errors.New("lost SECRET")}
	for _, change := range botChanges {
		t.Run(change.method+change.path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMessengerFixture(t)
				m.store.err = lost
				result := m.device(change.method, change.path, change.body)
				code := "mattermost_unavailable"
				if strings.HasPrefix(change.path, telegramPath) {
					code = "telegram_unavailable"
				}
				wantError(t, result, http.StatusServiceUnavailable, code)
				if got := m.heard(); got != 1 {
					t.Errorf("a lost answer sent %d events", got)
				}
				if logged := m.logs.String(); strings.Contains(logged, "SECRET") || !strings.Contains(logged, `"event":"api_operation_failed"`) && !strings.Contains(logged, `"event":"telegram_configure_failed"`) {
					t.Errorf("the failure left %s", logged)
				}
				if lines := changes(t, &m.logs); len(lines) != 1 || lines[0]["outcome"] != "unconfirmed" {
					t.Errorf("a lost answer left %v", lines)
				}

				m.store.err = nil
				m.connect()
				time.Sleep(10 * time.Minute) // the gate records the next use
				before := maps.Clone(m.store.records)
				m.mobileHTTPFixture.store.mu.Lock()
				m.mobileHTTPFixture.store.onTouch = func(ctx context.Context) {
					if err := m.service.RevokeMobileDevice(ctx, auth.OwnerID, deviceID(m.token)); err != nil {
						t.Error(err)
					}
				}
				m.mobileHTTPFixture.store.mu.Unlock()
				wantMobile401(t, m.device(change.method, change.path, change.body), "revoked")
				if m.store.writes != 0 || !reflect.DeepEqual(before, m.store.records) {
					t.Error("a revoked device wrote")
				}
			})
		})
	}
}
