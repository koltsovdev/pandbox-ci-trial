package telegram

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

func bindingReplyWorker(t *testing.T) (*worker, *[]string) {
	t.Helper()
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(&vaultRepository{}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(Dependencies{Credentials: vault, Links: &testLinks{}, Logger: logger})
	cfg := credentials.TelegramConfig{BotID: testBot, BotToken: botToken, Username: "fixture_bot"}
	if err := s.save(t.Context(), "owner", cfg); err != nil {
		t.Fatal(err)
	}
	w := &worker{
		service: s, ctx: t.Context(), config: cfg, owner: "owner", startedAt: time.Now().Truncate(time.Second),
		client: newClient(botToken), botPacer: delivery.NewPacer(botWriteInterval, logger),
	}
	w.ready.Store(true)
	s.worker = w
	var replies []string
	w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/setMyCommands") {
			var input struct {
				Scope    botCommandScope `json:"scope"`
				Commands []botCommand    `json:"commands"`
			}
			private := botCommandScope{Type: "chat", ChatID: testOwner}
			groups := botCommandScope{Type: "all_group_chats"}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || (input.Scope != private && input.Scope != groups) ||
				w.bound.Load() != testOwner || !slices.Equal(input.Commands, unlinkedOwnerCommands) {
				t.Error("binding registered commands outside the verified unlinked scopes")
			}
			return botOK(true)
		}
		if !strings.HasSuffix(req.URL.Path, "/sendMessage") {
			t.Error("binding feedback attempted an unexpected Telegram method")
		}
		var dm sendMessage
		if err := json.NewDecoder(req.Body).Decode(&dm); err != nil || dm.ChatID != testOwner {
			t.Error("binding feedback escaped the verified DM")
		}
		replies = append(replies, dm.Text)
		return botOK(message{ID: 1, Chat: chat{ID: testOwner, Type: chatPrivate}})
	})
	return w, &replies
}

func bindingDM(id int64, text string) message {
	return message{ID: id, Date: time.Now().Unix(), Text: text,
		Chat: chat{ID: testOwner, Type: chatPrivate}, From: &user{ID: testOwner}}
}

func TestTelegramBindingFeedbackSharesCapAndDeduplicatesPastExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, replies := bindingReplyWorker(t)
		dm := func(m message) { w.handle(update{Message: &m}); synctest.Wait() }

		absent := bindingDM(1, "999999")
		dm(absent)
		time.Sleep(bindingReplyInterval)
		dm(absent)
		dm(bindingDM(2, "/start@FIXTURE_BOT"))
		time.Sleep(bindingReplyInterval)
		dm(bindingDM(3, "/start@someone_else"))
		dm(bindingDM(4, "/start 123456"))
		wrongGroup := bindingDM(5, "999999")
		wrongGroup.Chat = chat{ID: testGroup, Type: chatGroup}
		dm(wrongGroup)
		wrongGroup.Text = "/start"
		dm(wrongGroup)
		foreign := bindingDM(6, "/start")
		foreign.From = &user{ID: testOwner + 1}
		dm(foreign)
		old := bindingDM(7, "/start")
		old.Date -= int64(bindingReplyAge/time.Second) + 1
		dm(old)
		old.ID, old.Text = 20, "999999"
		dm(old)

		code, err := w.service.IssueCode(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		wrong := "999999"
		if code.Value == wrong {
			wrong = "000000"
		}
		stale := bindingDM(8, code.Value)
		stale.Date--
		dm(stale)
		for id := int64(9); id < 14; id++ {
			dm(bindingDM(id, wrong))
		}
		if w.service.codes.PendingUntil(instance(testBot)) != nil {
			t.Fatal("five distinct incorrect DMs did not exhaust the challenge")
		}
		suppressed := bindingDM(14, wrong)
		dm(suppressed)
		time.Sleep(bindingReplyInterval)
		dm(suppressed)
		dm(bindingDM(15, wrong))
		time.Sleep(bindingReplyInterval)
		dm(bindingDM(16, "/start"))
		time.Sleep(5 * time.Minute)
		expiring, err := w.service.IssueCode(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(expiring.ExpiresAt))
		dm(bindingDM(17, expiring.Value))
		want := []string{bindingRefused, bindingHelp, bindingRefused, bindingRefused, bindingHelp, bindingRefused}
		if !reflect.DeepEqual(*replies, want) {
			t.Fatalf("binding replies = %q, want %q", *replies, want)
		}
	})
}

func TestTelegramBindingPaddedPasteWorksAndStartStaysOutOfConversation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, replies := bindingReplyWorker(t)
		code, err := w.service.IssueCode(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		start := bindingDM(1, "/start "+code.Value)
		w.handle(update{Message: &start})
		synctest.Wait()
		if w.bound.Load() != 0 || w.service.codes.PendingUntil(instance(testBot)) == nil || len(*replies) != 0 {
			t.Fatal("a start payload affected the pending challenge")
		}
		paste := bindingDM(2, " \t"+code.Value[:3]+"-"+code.Value[3:]+"\n")
		w.handle(update{Message: &paste})
		synctest.Wait()
		settings, err := w.service.Settings(t.Context(), "owner")
		if err != nil || settings.BoundUserID != idString(testOwner) || !reflect.DeepEqual(*replies, []string{linkedConfirmation}) {
			t.Fatal("a padded paste did not link and confirm the owner")
		}
		time.Sleep(time.Second)
		for i, text := range []string{"/start", "/start@FIXTURE_BOT", "/start " + code.Value} {
			start := bindingDM(int64(3+i), text)
			w.handle(update{Message: &start})
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !reflect.DeepEqual(*replies, []string{linkedConfirmation, "Send /new to set up a Pandbox room for this chat."}) {
			t.Fatal("bound /start did not stay in the wizard entry point")
		}
		if !w.acceptMessage(bindingDM(4, "ordinary input")) {
			t.Fatal("ordinary owner input was blocked")
		}
	})
}
