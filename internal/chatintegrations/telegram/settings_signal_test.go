package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

// The settings page hears of every change of the poller's state, and of
// nothing else: a healthy poll, and a failure after a failure, change nothing.
func TestTelegramSettingsSignals(t *testing.T) {
	heard := 0
	service := New(Dependencies{SettingsChanged: func() { heard++ }})
	var answer error
	client := newClient(botToken)
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if answer != nil {
			return nil, answer
		}
		return botOK([]update{})
	})
	w := &worker{service: service, client: client, ctx: t.Context()}
	want := func(step string, count int) {
		t.Helper()
		if heard != count {
			t.Fatalf("%s: heard %d times, want %d", step, heard, count)
		}
		heard = 0
	}
	poll := func(err error) {
		answer = err
		_, _ = w.updates(t.Context(), 0, 1, 0)
	}
	poll(nil)
	want("the first poll", 1)
	poll(nil)
	want("another poll", 0)
	poll(errors.New("no network"))
	want("a failed poll", 1)
	poll(errors.New("no network"))
	want("another failure", 0)
	poll(nil)
	want("a recovery", 1)

	service.setPollProblem(PollOtherReceiver)
	want("a stopped poller", 1)
	service.setPollProblem(PollOtherReceiver)
	want("the same problem", 0)
	if settings := service.settings("owner", credentials.TelegramConfig{BotID: testBot}); settings.PollReason != "other_receiver" || settings.PollProblem == "" {
		t.Fatalf("settings = %+v", settings)
	}
	service.reload()
	want("a restart", 1)
	service.reload()
	want("a restart of a healthy poller", 0)
}

// A stopped poller is not restarted for a device that may not ask.
func TestTelegramRetryAsksFirst(t *testing.T) {
	refused := errors.New("revoked")
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(&vaultRepository{}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	service := New(Dependencies{Credentials: vault})
	if err := service.save(t.Context(), "owner", credentials.TelegramConfig{BotID: testBot, Username: "pandbox_bot", BotToken: botToken}); err != nil {
		t.Fatal(err)
	}
	service.pollProblem = PollUpdatesRejected
	if _, err := service.RetryPolling(t.Context(), "owner", func(context.Context) error { return refused }); !errors.Is(err, refused) || service.pollProblem == "" || len(service.changed) != 0 {
		t.Fatalf("refused retry = %v, problem %q, %d wakes", err, service.pollProblem, len(service.changed))
	}
	if settings, err := service.RetryPolling(t.Context(), "owner", func(context.Context) error { return nil }); err != nil || settings.PollReason != "" || len(service.changed) != 1 {
		t.Fatalf("retry = %+v, %v, %d wakes", settings, err, len(service.changed))
	}
}
