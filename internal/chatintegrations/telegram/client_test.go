package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const botToken = "1099511627776:private_test_canary"

func TestBotAPIConfirmsDestinationAndDoesNotExposeToken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"accepted", 200, `{"ok":true,"result":{"message_id":17,"chat":{"id":-1099511627790}}}`, nil},
		{"wrong chat", 200, `{"ok":true,"result":{"message_id":17,"chat":{"id":-1099511627890}}}`, errUnconfirmed},
		{"no message", 200, `{"ok":true,"result":{}}`, errUnconfirmed},
		{"bad ACK", 200, `{"ok":true,`, errUnconfirmed},
		{"unconfirmed upstream", 502, fmt.Sprintf(`{"ok":false,"error_code":502,"description":%q}`, botToken), errUnconfirmed},
		{"unconfirmed HTTP rate limit", 429, "rate limited", errUnconfirmed},
		{"rate limit", 429, `{"ok":false,"error_code":429,"parameters":{"retry_after":3}}`, delivery.RateLimited{RetryAfter: 3 * time.Second}},
		{"refused", 403, fmt.Sprintf(`{"ok":false,"error_code":403,"description":%q}`, botToken), apiRefusal{code: 403}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/bot"+botToken+"/sendMessage" {
					t.Error("unexpected API method or path")
				}
				var request sendMessage
				if json.NewDecoder(r.Body).Decode(&request) != nil || request.ChatID != -1099511627790 || request.Text != "Hello ø 👋" {
					t.Errorf("wire request = %+v", request)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer remote.Close()
			api := newClient(botToken)
			api.origin = remote.URL
			_, err := api.send(t.Context(), sendMessage{ChatID: -1099511627790, Text: "Hello ø 👋"})
			if !errors.Is(err, tc.want) || err != nil && strings.Contains(err.Error(), botToken) {
				t.Errorf("send returned wrong error or exposed token for %s", tc.name)
			}
		})
	}
	api := newClient(botToken)
	api.origin = ":bad-url"
	_, err := api.bot(t.Context())
	var failure ConfigureFailure
	if !errors.Is(err, errUnconfirmed) || !errors.As(err, &failure) || failure.Stage != getMeStage || failure.Class != "request_setup" {
		t.Fatal("request setup error was not classified")
	}
}

func TestBotAPIAmbiguousWriteKeepsSafeDiagnostics(t *testing.T) {
	const private = "private response marker"
	for _, test := range []struct {
		name      string
		transport roundTripFunc
		want      writeFailure
	}{
		{"transport", func(*http.Request) (*http.Response, error) {
			return nil, errors.New(private)
		}, writeFailure{operation: "sendMessage", class: "transport"}},
		{"timeout", func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("%s: %w", private, context.DeadlineExceeded)
		}, writeFailure{operation: "sendMessage", class: "timeout"}},
		{"broken body", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(errors.New(private)))}, nil
		}, writeFailure{operation: "sendMessage", class: "response_read", status: http.StatusOK}},
		{"upstream status", func(*http.Request) (*http.Response, error) {
			return botResponse(http.StatusBadGateway, map[string]any{"ok": false, "description": private})
		}, writeFailure{operation: "sendMessage", class: "upstream_status", status: http.StatusBadGateway}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newClient(botToken)
			api.http.Transport = test.transport
			_, err := api.send(t.Context(), sendMessage{ChatID: testGroup, Text: private})
			var failure writeFailure
			if !errors.Is(err, errUnconfirmed) || !errors.As(err, &failure) || failure != test.want {
				t.Fatalf("write failure = %+v, want %+v", failure, test.want)
			}
			diagnostic := err.Error()
			if !strings.Contains(diagnostic, test.want.operation) || !strings.Contains(diagnostic, string(test.want.class)) ||
				(test.want.status != 0 && !strings.Contains(diagnostic, fmt.Sprintf("HTTP %d", test.want.status))) ||
				strings.Contains(diagnostic, botToken) || strings.Contains(diagnostic, private) {
				t.Fatal("missing or unsafe Telegram write diagnosis")
			}
		})
	}
}

func TestBotVerificationUsesSeparateMethodDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newClient(botToken)
		api.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			switch req.URL.Path {
			case "/bot" + botToken + "/getMe":
				time.Sleep(requestTimeout - time.Second)
				return botOK(user{ID: 10, IsBot: true, Username: "test_bot"})
			case "/bot" + botToken + "/getWebhookInfo":
				<-req.Context().Done()
				return nil, req.Context().Err()
			default:
				t.Fatal("unexpected Telegram verification method")
				return nil, nil
			}
		})
		started := time.Now()
		_, err := verifyBot(t.Context(), api)
		var failure ConfigureFailure
		if !errors.As(err, &failure) || failure.Stage != getWebhookInfoStage || failure.Class != "timeout" {
			t.Fatalf("verification failure = %v (%+v)", err, failure)
		}
		if elapsed := time.Since(started); elapsed != 2*requestTimeout-time.Second {
			t.Fatalf("verification took %s, want %s", elapsed, 2*requestTimeout-time.Second)
		}
	})
}

type pollCall struct {
	offset         int64
	limit, timeout int
}
type pollFunc func(pollCall) ([]update, error)

func (f pollFunc) updates(_ context.Context, offset int64, limit, timeout int) ([]update, error) {
	return f(pollCall{offset, limit, timeout})
}

func TestPollReplaysBacklogAndKeepsOffsetOnRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []pollCall
		var handled []int64
		var ready int
		api := pollFunc(func(call pollCall) ([]update, error) {
			calls = append(calls, call)
			switch len(calls) {
			case 1:
				return nil, errUnconfirmed
			case 2:
				return []update{{ID: 87}}, nil
			case 3:
				return []update{{ID: 91}, {ID: 90}, {ID: 90}}, nil
			case 4:
				return nil, errUnconfirmed
			case 5:
				return []update{{ID: 92}}, nil
			default:
				return nil, apiRefusal{code: 409}
			}
		})
		err := poll(t.Context(), api, func() { ready++ }, func(value update) {
			handled = append(handled, value.ID)
			value.settled()
		})
		long := pollTimeoutSeconds
		want := []pollCall{{0, 100, 0}, {0, 100, 0}, {88, 100, long}, {92, 100, long}, {92, 100, long}, {93, 100, long}}
		if err != (apiRefusal{code: 409}) || !reflect.DeepEqual(calls, want) || !reflect.DeepEqual(handled, []int64{87, 90, 91, 92}) || ready != 1 {
			t.Fatalf("poll returned %v, called %+v, delivered %v, ready %d", err, calls, handled, ready)
		}
	})
}

func TestPollAcceptsLowerUpdateIDAfterLongSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		longPoll := pollTimeoutSeconds
		calls := []struct {
			request pollCall
			idle    time.Duration
			result  []update
			err     error
		}{
			{request: pollCall{0, 100, 0}, result: []update{{ID: 1000}}},
			{request: pollCall{1001, 100, longPoll}, result: []update{{ID: 1001}}},
			{request: pollCall{1002, 100, longPoll}, idle: 6*24*time.Hour - time.Minute},
			{request: pollCall{1002, 100, longPoll}, idle: time.Minute},
			{request: pollCall{0, 100, longPoll}, result: []update{{ID: 23}}},
			{request: pollCall{24, 100, longPoll}, err: apiRefusal{code: 409}},
		}
		var handled []int64
		var ready, i int
		api := pollFunc(func(request pollCall) ([]update, error) {
			expected := calls[i]
			i++
			if request != expected.request {
				t.Fatalf("poll %d: got %+v, want %+v", i, request, expected.request)
			}
			time.Sleep(expected.idle)
			return expected.result, expected.err
		})
		err := poll(t.Context(), api, func() { ready++ }, func(value update) {
			handled = append(handled, value.ID)
			value.settled()
		})
		if err != (apiRefusal{code: 409}) || i != len(calls) || ready != 1 || !reflect.DeepEqual(handled, []int64{1000, 1001, 23}) {
			t.Fatalf("poll returned %v after %d calls, ready %d, updates %v", err, i, ready, handled)
		}
	})
}

func TestSplitKeepsAllUnicodeTextWithinTelegramLimit(t *testing.T) {
	text := strings.Repeat("ø👋", 5000) + "end"
	limit := textLimit - textWidth("Primary · Codex\n\n")
	parts := splitText(text, limit)
	if len(parts) < 2 || strings.Join(parts, "") != text {
		t.Fatal("text was lost")
	}
	for _, part := range parts {
		if len(part) == 0 || textWidth(part) > limit {
			t.Fatalf("part is outside limit: %d", textWidth(part))
		}
	}
}
