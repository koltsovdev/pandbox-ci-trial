package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type vaultRepository struct {
	credentials.Repository
	mu            sync.Mutex
	record        credentials.Record
	refuseReplace bool
}

func (v *vaultRepository) UpsertCredential(_ context.Context, record credentials.Record) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.record.ID != "" {
		record.CreatedAt = v.record.CreatedAt
	}
	v.record = record
	return nil
}

func (v *vaultRepository) ReplaceCredentialVersion(_ context.Context, record credentials.Record, ciphertext []byte) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.refuseReplace {
		return false, nil
	}
	if v.record.ID != record.ID || v.record.OwnerID != record.OwnerID || !bytes.Equal(v.record.Ciphertext, ciphertext) {
		return false, nil
	}
	v.record = record
	return true, nil
}

func (v *vaultRepository) CredentialByID(_ context.Context, id string) (credentials.Record, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.record.ID != id {
		return credentials.Record{}, credentials.ErrNotFound
	}
	return v.record, nil
}

func (v *vaultRepository) DeleteCredentialVersion(_ context.Context, owner, id string, ciphertext []byte) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.record.ID != id || v.record.OwnerID != owner || !bytes.Equal(v.record.Ciphertext, ciphertext) {
		return false, nil
	}
	v.record = credentials.Record{}
	return true, nil
}

func (*testLinks) TelegramLinks(context.Context, string, int64) ([]Link, error) { return nil, nil }

func TestTelegramVerificationDistinguishesRefusalFromUnavailable(t *testing.T) {
	for _, tt := range []struct {
		status int
		want   error
	}{
		{http.StatusUnauthorized, ErrVerification},
		{http.StatusBadGateway, errUnconfirmed},
	} {
		api := newClient(botToken)
		api.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return botResponse(tt.status, map[string]any{"ok": false, "error_code": tt.status})
		})
		if _, err := verifyBot(t.Context(), api); !errors.Is(err, tt.want) {
			t.Errorf("verification after HTTP %d = %v, want %v", tt.status, err, tt.want)
		}
	}
}

func TestTelegramWorkerBindsInDMAndJoinsPollingOnRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{11}, 32))
		if err != nil {
			t.Fatal(err)
		}
		vault, err := credentials.NewService(&vaultRepository{}, cipher)
		if err != nil {
			t.Fatal(err)
		}
		svc := New(Dependencies{Credentials: vault, Links: &testLinks{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		inbound := make(chan update)
		listening := make(chan string, 8)
		var haveWebhook atomic.Bool
		var active, bootstraps atomic.Int32
		confirmations := make(chan sendMessage, 4)
		var clearedGroupScopes []string
		svc.newClient = func(token string) client {
			cl := newClient(token)
			cl.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch method := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]; method {
				case "getMe":
					id := testBot
					if strings.HasSuffix(token, "different_bot") {
						id++
					}
					return botOK(user{ID: id, IsBot: true, Username: "test_bot", CanReadAllGroupMessages: true})
				case "getWebhookInfo":
					var url string
					if haveWebhook.Load() {
						url = "https://another.example/hook"
					}
					return botOK(map[string]string{"url": url})
				case "getUpdates":
					if active.Add(1) != 1 {
						t.Error("two getUpdates requests overlap")
					}
					defer active.Add(-1)
					var input struct {
						Offset  int64 `json:"offset"`
						Timeout int   `json:"timeout"`
					}
					_ = json.NewDecoder(req.Body).Decode(&input)
					if input.Offset == 0 && input.Timeout == 0 {
						bootstraps.Add(1)
						return botOK([]update{})
					}
					select {
					case listening <- token:
					default:
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case event := <-inbound:
						return botOK([]update{event})
					}
				case "deleteMyCommands":
					var input struct {
						Scope botCommandScope `json:"scope"`
					}
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Errorf("invalid command scope: %v", err)
					}
					if input.Scope == (botCommandScope{Type: "all_group_chats"}) {
						clearedGroupScopes = append(clearedGroupScopes, token)
					}
					return botOK(true)
				case "setMyCommands":
					return botOK(true)
				case "sendMessage":
					var input sendMessage
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Error("could not parse the confirmation DM")
					}
					config, _, err := svc.config(req.Context(), "owner")
					if err != nil || config.BoundUserID != testOwner {
						t.Error("confirmation was sent before durable owner binding")
					}
					confirmations <- input
					return botOK(message{ID: 99, Chat: chat{ID: input.ChatID, Type: chatPrivate}})
				default:
					t.Errorf("unexpected API method %s", method)
					return nil, errUnconfirmed
				}
			})
			return cl
		}
		const owner = "owner"
		haveWebhook.Store(true)
		if _, err := svc.Configure(t.Context(), owner, botToken); !errors.Is(err, ErrWebhook) {
			t.Fatalf("webhook conflict: %v", err)
		}
		haveWebhook.Store(false)
		if cfg, err := svc.Configure(t.Context(), owner, botToken); err != nil || cfg.BotID != idString(testBot) {
			t.Fatalf("configure = %+v, %v", cfg, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); svc.Run(ctx, owner) }()
		defer func() { cancel(); <-done }()
		<-listening
		code, err := svc.IssueCode(t.Context(), owner)
		if err != nil {
			t.Fatal(err)
		}
		exposure := message{ID: 1, Date: time.Now().Unix() - 1, Chat: chat{ID: testGroup, Type: "supergroup"}, SenderChat: &chat{ID: testGroup}, Text: code.Value}
		inbound <- update{ID: 7, Message: &exposure}
		<-listening
		cfg, _ := svc.Settings(t.Context(), owner)
		if cfg.BoundUserID != "" || cfg.BindingCodeExpiresAt == nil {
			t.Fatal("a group exposure predating issuance spent the new challenge")
		}
		exposure.Date++
		inbound <- update{ID: 8, Message: &exposure}
		<-listening
		inbound <- update{ID: 9, Message: &message{ID: 2, From: &user{ID: testOwner}, Chat: chat{ID: testOwner, Type: "private"}, Text: code.Value}}
		<-listening
		cfg, _ = svc.Settings(t.Context(), owner)
		if cfg.BoundUserID != "" || cfg.BindingCodeExpiresAt != nil {
			t.Fatal("code exposed in a group linked an owner or remained usable")
		}
		code, err = svc.IssueCode(t.Context(), owner)
		if err != nil {
			t.Fatal(err)
		}
		boundAt := time.Now().Unix()
		inbound <- update{ID: 10, Message: &message{ID: 3, Date: boundAt, From: &user{ID: testOwner}, Chat: chat{ID: testOwner, Type: "private"}, Text: code.Value[:3] + " " + code.Value[3:]}}
		<-listening
		cfg, _ = svc.Settings(t.Context(), owner)
		if cfg.BoundUserID != idString(testOwner) || cfg.BindingCodeExpiresAt != nil {
			t.Fatalf("owner was not bound: %+v", cfg)
		}
		synctest.Wait()
		if len(confirmations) != 1 {
			t.Fatalf("got %d confirmation DMs, want exactly one", len(confirmations))
		}
		if confirmation := <-confirmations; confirmation.ChatID != testOwner || confirmation.Text != linkedConfirmation {
			t.Fatal("wrong binding confirmation")
		}
		svc.mu.Lock()
		live := svc.worker
		svc.mu.Unlock()
		_, originalPolicy := live.currentStatusCardPolicy()
		cfg, err = svc.ConfigureSettings(t.Context(), owner, "", credentials.ChannelHeaderFull)
		mode, policy := live.currentStatusCardPolicy()
		if err != nil || cfg.StatusCardMode != credentials.ChannelHeaderFull || mode != cfg.StatusCardMode ||
			policy.Err() != nil || originalPolicy.Err() == nil || live.ctx.Err() != nil || bootstraps.Load() != 1 {
			t.Fatalf("changing status card mode replaced or failed to update the poller: %+v, %v", cfg, err)
		}
		const rotatedToken = "1099511627776:rotated_token"
		cfg, err = svc.Configure(t.Context(), owner, rotatedToken)
		if err != nil || cfg.BoundUserID != idString(testOwner) || cfg.StatusCardMode != credentials.ChannelHeaderFull {
			t.Fatalf("rotation: %+v, %v", cfg, err)
		}
		if event := <-listening; event != rotatedToken {
			t.Fatal("rotated worker did not take over")
		}
		svc.mu.Lock()
		restarted := svc.worker
		svc.mu.Unlock()
		fresh := message{ID: 4, Date: boundAt + 1, From: &user{ID: testOwner}, Chat: chat{ID: testOwner, Type: "private"}, Text: "fresh"}
		stale := fresh
		stale.Date = boundAt
		other := fresh
		other.From = &user{ID: testOwner + 1}
		if restarted.boundAfter.Load() != boundAt || !restarted.acceptMessage(fresh) || restarted.acceptMessage(stale) || restarted.acceptMessage(other) {
			t.Fatal("restart did not preserve the exact binding fence across a preference edit and token rotation")
		}
		cfg, err = svc.Configure(t.Context(), owner, "1099511627777:different_bot")
		if err != nil || cfg.BoundUserID != "" || cfg.BotID == idString(testBot) || cfg.StatusCardMode != credentials.ChannelHeaderOff {
			t.Fatalf("replacement: %+v, %v", cfg, err)
		}
		if len(clearedGroupScopes) != 1 || clearedGroupScopes[0] != rotatedToken {
			t.Fatal("replacement did not clear the group menu on the previous bot only")
		}
		<-listening
		if err := svc.Disconnect(t.Context(), owner, func(context.Context) error { return nil }); err != nil || active.Load() != 0 || bootstraps.Load() != 3 {
			t.Fatalf("disconnect: %v, active %d, starts %d", err, active.Load(), bootstraps.Load())
		}
		if _, err := svc.IssueCode(t.Context(), owner); !errors.Is(err, ErrNotConfigured) {
			t.Fatal(err)
		}
	})
}

func TestFailedTelegramBindingWriteDoesNotSendConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{11}, 32))
		if err != nil {
			t.Fatal(err)
		}
		vault, err := credentials.NewService(&vaultRepository{refuseReplace: true}, cipher)
		if err != nil {
			t.Fatal(err)
		}
		s := New(Dependencies{Credentials: vault, Links: &testLinks{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		config := credentials.TelegramConfig{BotID: testBot, BotToken: botToken, Username: "testbot"}
		if err := s.save(t.Context(), "owner", config); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := &worker{service: s, config: config, owner: "owner", ctx: ctx, cancel: cancel}
		s.worker = w
		w.client = newClient(botToken)
		w.client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("an unconfirmed binding made an outbound Telegram call")
			return nil, errUnconfirmed
		})
		w.ready.Store(true)
		code, err := s.IssueCode(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		w.handle(update{Message: &message{ID: 1, Date: time.Now().Unix(),
			From: &user{ID: testOwner}, Chat: chat{ID: testOwner, Type: chatPrivate}, Text: code.Value}})
		w.tasks.Wait()
		settings, err := s.Settings(t.Context(), "owner")
		if err != nil || settings.BoundUserID != "" || settings.BindingCodeExpiresAt != nil {
			t.Fatal("a failed write left a binding or a reusable code")
		}
	})
}
