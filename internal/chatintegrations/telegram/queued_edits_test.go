package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

type queuedEditSource struct {
	*outputSource
	firstStarted chan struct{}
	release      chan struct{}
}

func (s queuedEditSource) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	if request.Text == "blocking input" {
		close(s.firstStarted)
		select {
		case <-s.release:
		case <-ctx.Done():
			return conversation.Message{}, ctx.Err()
		}
	}
	return s.outputSource.SendMessage(ctx, request)
}

func TestTelegramEditsOnlyChangeQueuedOwnerInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		source := queuedEditSource{f.source, make(chan struct{}), make(chan struct{})}
		w.service.deps.Conversations = source
		at := time.Now()
		first := telegramCommand(1, at, "blocking input")
		second := telegramCommand(2, at, "queued original")
		third := telegramCommand(3, at, "another original")
		firstDone := dispatchRoomCommand(w, first)
		<-source.firstStarted
		secondDone := dispatchRoomCommand(w, second)
		thirdDone := dispatchRoomCommand(w, third)
		edit := func(original message, body string, sender int64) {
			original.EditDate, original.Text, original.From = at.Unix()+1, body, &user{ID: sender}
			w.handle(update{EditedMessage: &original})
		}
		edit(second, "queued owner edit", testOwner)
		edit(second, "forged update", testOwner+1)
		edit(first, "late edit", testOwner)
		edit(third, "someone else's edit", testOwner+1)
		close(source.release)
		<-firstDone
		<-secondDone
		<-thirdDone
		edit(second, "edit after admission", testOwner)
		synctest.Wait()
		var got []string
		for _, input := range f.source.inputs {
			got = append(got, input.Text)
		}
		want := []string{"blocking input", "queued owner edit", "another original"}
		if !slices.Equal(got, want) {
			t.Fatalf("admitted inputs = %q, want %q", got, want)
		}
	})
}

func TestTelegramPollSubscribesToEditedMessage(t *testing.T) {
	c := newClient(botToken)
	c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Types []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if want := []string{"message", "edited_message", "callback_query", "my_chat_member"}; !slices.Equal(body.Types, want) {
			t.Fatalf("updates = %v, want %v", body.Types, want)
		}
		return botOK([]update{{ID: 1, EditedMessage: &message{ID: 42, EditDate: 123}}})
	})
	updates, err := c.updates(t.Context(), 0, 10, 0)
	if err != nil || len(updates) != 1 || updates[0].EditedMessage == nil || updates[0].EditedMessage.EditDate != 123 {
		t.Fatalf("edited message was not decoded: %+v, %v", updates, err)
	}
}
