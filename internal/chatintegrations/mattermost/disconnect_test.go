package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

func anyoneMayWrite(context.Context) error { return nil }

type disconnectCredentials struct {
	inboundCredentials
	onDelete      func()
	deleteOutcome string
}

func (c *disconnectCredentials) DeleteCredentialVersion(_ context.Context, owner, id string, ciphertext []byte) (bool, error) {
	if c.onDelete != nil {
		c.onDelete()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.record.OwnerID != owner || c.record.ID != id || !bytes.Equal(c.record.Ciphertext, ciphertext) {
		return false, nil
	}
	if c.deleteOutcome != "write unavailable" {
		c.record = credentials.Record{}
	}
	if c.deleteOutcome != "" {
		return false, errors.New(c.deleteOutcome)
	}
	return true, nil
}

func disconnectService(t *testing.T, repository credentials.Repository, config credentials.MattermostConfig) *Service {
	t.Helper()
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(repository, cipher)
	if err != nil {
		t.Fatal(err)
	}
	service := New(Dependencies{Credentials: vault, PublicOrigin: config.PublicURL})
	if err := service.save(t.Context(), "owner", config); err != nil {
		t.Fatal(err)
	}
	return service
}

func TestDisconnectSerializesWithRedeemAndConfigure(t *testing.T) {
	deleteStarted := make(chan struct{})
	releaseDelete := make(chan struct{})
	dmChecked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out)
		switch req.URL.Path {
		case "/api/v4/channels/dm":
			_ = reply.Encode(channel{ID: "dm", Type: "D"})
		case "/api/v4/channels/dm/members":
			_ = reply.Encode([]map[string]string{{"user_id": "bot"}, {"user_id": "chat-owner"}})
			close(dmChecked)
		case "/api/v4/users/me":
			_ = reply.Encode(user{ID: "bot", Username: "pandbox", IsBot: true})
		case "/api/v4/config/client":
			_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
		default:
			t.Errorf("unexpected request during Disconnect: %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	release := func() {
		select {
		case <-releaseDelete:
		default:
			close(releaseDelete)
		}
	}
	defer release()
	repository := &disconnectCredentials{onDelete: func() { close(deleteStarted); <-releaseDelete }}
	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: "https://pandbox.example", BotID: "bot",
		BotUsername: "pandbox", BotToken: "old-token"}
	service := disconnectService(t, repository, config)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &worker{service: service, owner: "owner", ctx: ctx, cancel: cancel, config: config,
		client: newClient(server.URL, config.BotToken), scope: instance(config)}
	service.worker = w
	code, err := service.IssueCode(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}

	disconnected := make(chan error, 1)
	go func() { disconnected <- service.Disconnect(t.Context(), "owner", anyoneMayWrite) }()
	inboundReceive(t, deleteStarted)
	redeemed := make(chan struct{})
	go func() {
		defer close(redeemed)
		w.redeem(post{ID: "binding-dm", ChannelID: "dm", UserID: "chat-owner", Message: code.Value, CreateAt: time.Now().UnixMilli()})
	}()
	inboundReceive(t, dmChecked)
	configureStarted := make(chan struct{})
	configured := make(chan error, 1)
	go func() {
		close(configureStarted)
		_, err := service.Configure(t.Context(), "owner", SettingsInput{ServerURL: server.URL, BotToken: "new-token"})
		configured <- err
	}()
	inboundReceive(t, configureStarted)
	release()
	if err := inboundReceive(t, disconnected); err != nil {
		t.Fatal(err)
	}
	inboundReceive(t, redeemed)
	if err := inboundReceive(t, configured); err != nil {
		t.Fatal(err)
	}
	saved, err := service.config(t.Context(), "owner")
	if err != nil || saved.BotToken != "new-token" || saved.BoundUserID != "" || service.codes.Matches(w.scope, code.Value) {
		t.Fatal("a late redeem or delete changed the new configuration or left an old code valid")
	}
	if w.authorized("chat-owner") || w.ctx.Err() == nil {
		t.Fatal("Disconnect left the previous worker or its buttons active")
	}
}

func TestDisconnectConfirmsAnUncertainDelete(t *testing.T) {
	for _, outcome := range []string{"lost acknowledgement", "write unavailable"} {
		t.Run(outcome, func(t *testing.T) {
			repository := &disconnectCredentials{deleteOutcome: outcome}
			config := credentials.MattermostConfig{ServerURL: "https://chat.example", PublicURL: "https://pandbox.example",
				BotID: "bot", BotUsername: "pandbox", BotToken: "old-token", BoundUserID: "chat-owner"}
			service := disconnectService(t, repository, config)
			err := service.Disconnect(t.Context(), "owner", anyoneMayWrite)
			current, readErr := service.Settings(t.Context(), "owner")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if outcome == "lost acknowledgement" {
				if err != nil || current.BotID != "" || current.BoundUserID != "" {
					t.Fatalf("an absent credential did not confirm Disconnect: %+v, %v", current, err)
				}
			} else if !errors.Is(err, errDisconnectUnconfirmed) || current.BotID != config.BotID {
				t.Fatalf("failed Disconnect was treated as successful: %+v, %v", current, err)
			}
		})
	}
}
