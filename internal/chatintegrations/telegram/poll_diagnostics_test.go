package telegram

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestTelegramPollTimeoutClearsReadinessAndRecoveryRestoresIt(t *testing.T) {
	var logs bytes.Buffer
	client := newClient(botToken)
	calls := 0
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls <= 3 || calls == 5 {
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
			return nil, &url.Error{Op: "post", URL: req.URL.String(), Err: context.DeadlineExceeded}
		}
		return botOK([]update{})
	})
	service := New(Dependencies{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	w := &worker{service: service, client: client, ctx: t.Context()}
	w.ready.Store(true)
	if _, err := w.updates(t.Context(), 0, 100, 25); err == nil || w.ready.Load() {
		t.Fatal("timed-out poll left the worker ready to issue binding codes")
	}
	for range 2 {
		_, _ = w.updates(t.Context(), 0, 100, 25)
	}
	if _, err := w.updates(t.Context(), 0, 100, 25); err != nil || !w.ready.Load() {
		t.Fatalf("poll did not recover: %v", err)
	}
	if _, err := w.updates(t.Context(), 0, 100, 25); err == nil || w.ready.Load() {
		t.Fatal("another failed poll left the worker ready")
	}
	if _, err := w.updates(t.Context(), 0, 100, 25); err != nil || !w.ready.Load() {
		t.Fatal("another successful poll did not restore readiness")
	}
	got := logs.String()
	if strings.Count(got, "event=telegram_poll_failed") != 1 ||
		strings.Count(got, "event=telegram_poll_recovered") != 1 || !strings.Contains(got, "failed_attempts=3") {
		t.Error("poll failure logging was not rate-limited or recovery did not count the failures")
	}
	for _, field := range []string{"event=telegram_poll_failed", "error_class=timeout", "failure_phase=wait_headers", "event=telegram_poll_recovered"} {
		if !strings.Contains(got, field) {
			t.Errorf("missing safe field %s", field)
		}
	}
	if strings.Contains(got, botToken) || strings.Contains(got, "https://") {
		t.Error("poll diagnostic leaked request data")
	}
}

func TestUnboundPrivateIngressLogsDispositionWithoutMessageData(t *testing.T) {
	var logs bytes.Buffer
	w := &worker{ctx: t.Context(), config: credentials.TelegramConfig{BotID: testBot},
		service: New(Dependencies{Logger: slog.New(slog.NewTextHandler(&logs, nil))})}
	const sender = int64(8765432101234)
	base := message{ID: 1, Date: 2, From: &user{ID: sender}, Chat: chat{ID: sender, Type: chatPrivate}}
	w.handle(update{Message: &base})
	if logs.Len() != 0 {
		t.Fatal("unbound DM was logged without a live code")
	}
	scope := instance(testBot)
	if _, err := w.service.codes.Issue(scope); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*message)
	}{
		{"unrecognized_format", func(m *message) { m.Text = "message-canary" }},
		{"invalid_sender", func(m *message) {
			m.Text = "789-012"
			m.From = nil
		}},
		{"invalid_message", func(m *message) { m.ID = 0 }},
		{"redeem", func(m *message) { m.Text = "789-012" }},
	} {
		m := base
		tc.edit(&m)
		w.handle(update{Message: &m})
		if !strings.Contains(logs.String(), "disposition="+tc.name) {
			t.Errorf("missing disposition %s", tc.name)
		}
	}
	got := logs.String()
	w.service.codes.Invalidate(scope.Provider)
	w.handle(update{Message: &base})
	if logs.String() != got {
		t.Fatal("unbound DM was logged after the challenge ended")
	}
	for _, canary := range []string{"message-canary", "789-012", "8765432101234"} {
		if strings.Contains(got, canary) {
			t.Error("ingress diagnostic leaked message data")
		}
	}
}
