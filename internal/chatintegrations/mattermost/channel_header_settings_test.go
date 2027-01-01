package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type headerSettingsRepository struct {
	disconnectCredentials
	saveError error
	persist   bool
}

func (r *headerSettingsRepository) UpsertCredential(ctx context.Context, record credentials.Record) error {
	if r.saveError == nil || r.persist {
		if err := r.disconnectCredentials.UpsertCredential(ctx, record); err != nil {
			return err
		}
	}
	return r.saveError
}

func TestChannelHeaderModeRoundTrip(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		switch req.URL.Path {
		case "/api/v4/users/me":
			id := "bot"
			if req.Header.Get("Authorization") == "Bearer replacement-token" {
				id = "replacement-bot"
			}
			json.NewEncoder(out).Encode(user{ID: id, Username: id, IsBot: true})
		case "/api/v4/config/client":
			json.NewEncoder(out).Encode(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/channels/dm":
			json.NewEncoder(out).Encode(channel{ID: "dm", Type: "D"})
		case "/api/v4/channels/dm/members":
			json.NewEncoder(out).Encode([]map[string]string{{"user_id": "bot"}, {"user_id": "chat-owner"}})
		case "/api/v4/posts":
			json.NewEncoder(out).Encode(post{ID: "confirmation"})
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()

	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: "https://pandbox.example", BotID: "bot",
		BotUsername: "bot", BotToken: "fixture-token"}
	repository := &headerSettingsRepository{}
	service := disconnectService(t, repository, config)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &worker{service: service, ctx: ctx, cancel: cancel, owner: "owner", config: config, scope: instance(config),
		client: newClient(config.ServerURL, config.BotToken)}
	service.worker = w
	code, err := service.IssueCode(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	check := func(s *Service, want credentials.ChannelHeaderMode) {
		t.Helper()
		result, err := s.Settings(t.Context(), "owner")
		if err != nil || result.ChannelHeaderMode != want {
			t.Fatalf("Settings mode = %q, %v. Want %q", result.ChannelHeaderMode, err, want)
		}
	}
	check(service, credentials.ChannelHeaderOff)
	input := SettingsInput{ServerURL: server.URL}
	for _, mode := range []credentials.ChannelHeaderMode{credentials.ChannelHeaderOff, credentials.ChannelHeaderFull, credentials.ChannelHeaderWithoutContext} {
		input.ChannelHeaderMode = &mode
		result, err := service.Configure(t.Context(), "owner", input)
		if err != nil || result.ChannelHeaderMode != mode {
			t.Fatalf("Configure mode = %q, %v. Want %q", result.ChannelHeaderMode, err, mode)
		}
		check(New(service.deps), mode)
		input.ChannelHeaderMode = nil
		input.BotToken = "fixture-token"
		result, err = service.Configure(t.Context(), "owner", input)
		if err != nil || result.ChannelHeaderMode != mode {
			t.Fatalf("omitted mode = %q, %v. Want %q", result.ChannelHeaderMode, err, mode)
		}
		if ctx.Err() != nil || !service.codes.Matches(w.scope, code.Value) {
			t.Fatal("settings-only save restarted the worker or invalidated the binding code")
		}
	}
	for _, invalid := range []credentials.ChannelHeaderMode{"bogus", ""} {
		before := requests.Load()
		input.ChannelHeaderMode = &invalid
		if _, err := service.Configure(t.Context(), "owner", input); !errors.Is(err, ErrInvalidSettings) || requests.Load() != before {
			t.Fatalf("invalid mode reached Mattermost or was accepted: %v", err)
		}
		check(service, credentials.ChannelHeaderWithoutContext)
	}

	// The mode alone: the live worker takes it without a request to Mattermost,
	// and nothing is written for a caller that may not.
	asked := requests.Load()
	refused := errors.New("revoked")
	if _, err := service.SetChannelHeaderMode(t.Context(), "owner", credentials.ChannelHeaderFull, func(context.Context) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("refused mode = %v", err)
	}
	check(service, credentials.ChannelHeaderWithoutContext)
	for _, mode := range []credentials.ChannelHeaderMode{credentials.ChannelHeaderFull, credentials.ChannelHeaderWithoutContext} {
		result, err := service.SetChannelHeaderMode(t.Context(), "owner", mode, anyoneMayWrite)
		if err != nil || result.ChannelHeaderMode != mode || w.channelHeader.current(w.ctx, config.ChannelHeaderMode).mode != mode {
			t.Fatalf("SetChannelHeaderMode = %q, %v. Want %q", result.ChannelHeaderMode, err, mode)
		}
	}
	if requests.Load() != asked || ctx.Err() != nil || !service.codes.Matches(w.scope, code.Value) {
		t.Fatal("a mode asked Mattermost, restarted the worker or invalidated the binding code")
	}

	// Verify both failure outcomes before Settings has a chance to reconcile.
	saveError := errors.New("write acknowledgement unavailable")
	full := credentials.ChannelHeaderFull
	input.ChannelHeaderMode = &full
	for _, attempt := range []struct {
		persist bool
		want    credentials.ChannelHeaderMode
	}{
		{false, credentials.ChannelHeaderWithoutContext},
		{true, credentials.ChannelHeaderFull},
	} {
		repository.saveError, repository.persist = saveError, attempt.persist
		if _, err := service.Configure(t.Context(), "owner", input); !errors.Is(err, saveError) {
			t.Fatalf("save error was not reported: %v", err)
		}
		mode := w.channelHeader.current(w.ctx, config.ChannelHeaderMode)
		if mode.mode != attempt.want || ctx.Err() != nil || !service.codes.Matches(w.scope, code.Value) {
			t.Fatalf("after write failure, live mode = %q, want %q, worker error = %v", mode.mode, attempt.want, ctx.Err())
		}
		check(New(service.deps), attempt.want)
	}
	repository.saveError = nil
	w.discovery.Lock()
	w.redeem(post{ID: "binding-dm", ChannelID: "dm", UserID: "chat-owner", Message: code.Value, CreateAt: time.Now().UnixMilli()})
	w.tasks.Wait()
	w.discovery.Unlock()
	if !w.authorized("chat-owner") {
		t.Fatal("worker did not confirm the owner binding")
	}
	check(New(service.deps), credentials.ChannelHeaderFull)
	input.ChannelHeaderMode, input.BotToken = nil, "replacement-token"
	result, err := service.Configure(t.Context(), "owner", input)
	if err != nil || result.BotID != "replacement-bot" || result.ChannelHeaderMode != credentials.ChannelHeaderOff || ctx.Err() == nil {
		t.Fatalf("replacement did not reset header mode and worker: %+v, %v", result, err)
	}
	if err := service.Disconnect(t.Context(), "owner", anyoneMayWrite); err != nil {
		t.Fatal(err)
	}
	check(service, credentials.ChannelHeaderOff)
}
