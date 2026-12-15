package telegram

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramDeliveryDelayAllowsInputAndShowsOrderedStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "first held"), agentText(2, "later output"))
		w := f.worker
		r := w.room(testGroup)
		var recovering atomic.Bool
		recovering.Store(true)
		f.reply = func(input sendMessage) (*http.Response, error) {
			if recovering.Load() && strings.HasSuffix(input.Text, "first held") {
				if strings.HasPrefix(input.Text, possibleDuplicatePrefix) {
					return botResponse(http.StatusTooManyRequests, map[string]any{"ok": false, "error_code": 429,
						"parameters": map[string]int{"retry_after": 15}})
				}
				return nil, context.DeadlineExceeded
			}
			return nil, nil
		}
		w.checkLinkedChat(testGroup)
		time.Sleep(3 * groupWriteInterval)
		synctest.Wait()
		if delay := r.deliveryDelay.Load(); delay == nil || delay.seq != 1 || f.links.seq.Load() != 0 ||
			f.count("later output", testGroup) != 0 || f.count("", testOwner) != 0 {
			t.Fatal("unknown outcome was not held silently at the saved checkpoint")
		}
		at := time.Now()
		for i, text := range []string{"/status", "input while delivery waits", "/resume"} {
			<-dispatchRoomCommand(w, telegramCommand(int64(i+1), at, text))
		}
		if f.count("Chat delivery is delayed at conversation event 1 (rate limit). Later output is waiting.", testGroup) != 1 ||
			len(f.source.inputs) != 2 || f.source.inputs[0].To != conversation.Primary || f.source.inputs[1].Text != "/resume" {
			t.Fatalf("delay blocked input or retained the resume command: %+v", f.source.inputs)
		}
		f.postsMu.Lock()
		posts := append([]sendMessage(nil), f.posted...)
		f.postsMu.Unlock()
		for _, post := range posts {
			if post.Keyboard != nil || strings.Contains(post.Text, "Resuming can repeat") {
				t.Fatal("delivery retained a manual consent control")
			}
		}
		recovering.Store(false)
		<-r.output.Reader.Done
		if f.links.seq.Load() != 2 || f.count("later output", testGroup) != 1 || r.deliveryDelay.Load() != nil {
			t.Fatal("later output did not follow the held event")
		}
	})
}

func TestTelegramMarkedRecoveryYieldsToAvailabilityBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "pending"), agentText(2, "following"))
		w := f.worker
		r := w.room(testGroup)
		r.freshGeneration = ""
		var attempts atomic.Int32
		firstAttempt := make(chan struct{})
		f.reply = func(input sendMessage) (*http.Response, error) {
			if !strings.HasPrefix(input.Text, possibleDuplicatePrefix) {
				return nil, nil
			}
			if attempts.Add(1) == 1 {
				close(firstAttempt)
				return botResponse(http.StatusTooManyRequests, map[string]any{"ok": false, "error_code": 429,
					"parameters": map[string]int{"retry_after": 10}})
			}
			return nil, nil
		}
		w.checkLinkedChat(testGroup)
		select {
		case <-firstAttempt:
		case <-time.After(15 * time.Second):
			t.Fatal("the uncheckpointed head did not reach the provider")
		}
		synctest.Wait()
		if delay := r.deliveryDelay.Load(); delay == nil || delay.seq != 1 || delay.class != "rate limit" ||
			attempts.Load() != 1 || f.links.seq.Load() != 0 {
			t.Fatalf("marked attempt kept the reader inside provider retries: delay=%+v attempts=%d cursor=%d", delay, attempts.Load(), f.links.seq.Load())
		}
		<-r.output.Reader.Done
		if f.links.seq.Load() != 2 || attempts.Load() != 2 || f.count("following", testGroup) != 1 {
			t.Fatal("retry did not settle the marked head before delivering the next event")
		}
	})
}

func TestTelegramMarkedTextKeepsRequestBudgetAfterAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		sink := testOutputSink(f)
		request := sendMessage{Text: "pending"}
		f.reply = func(sendMessage) (*http.Response, error) { return nil, context.DeadlineExceeded }
		if result := sink.writePlain(t.Context(), 1, "test", request, false); result.Outcome != delivery.Unconfirmed {
			t.Fatalf("first text write was not ambiguous: %+v", result)
		}
		f.ownerProbe = func() (*http.Response, error) {
			time.Sleep(6 * time.Second)
			return nil, nil
		}
		confirmed := false
		f.worker.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/sendMessage") && !wait(r.Context(), 6*time.Second) {
				return nil, r.Context().Err()
			}
			return f.request(r)
		})
		f.reply = func(input sendMessage) (*http.Response, error) {
			confirmed = input.Text == possibleDuplicatePrefix+request.Text
			return nil, nil
		}
		if result := sink.writePlain(t.Context(), 1, "test", request, false); result.Outcome != delivery.Delivered || !confirmed {
			t.Fatalf("marked text did not get its own request budget: %+v, confirmed=%t", result, confirmed)
		}
	})
}

func TestTelegramRetriesMarkedRefusalWithoutRepostingRejectedEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		event := conversation.Event{Seq: 1, Type: conversation.EventOperationState, Role: conversation.Primary,
			Data: map[string]any{"kind": conversation.OperationCancel, "state": conversation.OperationCompleted}}
		f := setupChatFixture(t, event)
		const notice = "Pandbox could not deliver conversation event 1 in full."
		f.reply = func(input sendMessage) (*http.Response, error) {
			switch input.Text {
			case notice:
				return nil, context.DeadlineExceeded
			case possibleDuplicatePrefix + notice:
				return nil, nil
			default:
				return botRefusal(http.StatusBadRequest, http.StatusBadRequest, "Bad Request: message is too long")
			}
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 1 || len(f.posted) != 3 || !strings.Contains(f.posted[0].Text, "target turn has ended") ||
			f.posted[1].Text != notice || f.posted[2].Text != possibleDuplicatePrefix+notice {
			t.Fatalf("refusal lost its exact pending notice: cursor=%d, posts=%+v", f.links.seq.Load(), f.posted)
		}
	})
}

func TestTelegramOutputRecoversAccessWithOnePrivateNoticePerTransition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "pending access"))
		w := f.worker
		r := w.room(testGroup)
		var left atomic.Bool
		f.ownerProbe = func() (*http.Response, error) {
			if left.Load() {
				return botOK(chatMember{User: user{ID: testOwner}, Status: "left"})
			}
			return nil, nil
		}
		f.reply = func(input sendMessage) (*http.Response, error) {
			if input.ChatID == testGroup && f.count("pending access", testGroup) == 1 {
				left.Store(true)
				return botRefusal(http.StatusForbidden, http.StatusForbidden, "Forbidden: access denied")
			}
			return nil, nil
		}
		w.checkLinkedChat(testGroup)
		time.Sleep(3 * groupWriteInterval)
		synctest.Wait()
		<-dispatchRoomCommand(w, telegramCommand(1, time.Now(), "input with no access"))
		if f.links.seq.Load() != 0 || f.count("paused Telegram output", testOwner) != 1 ||
			f.count("has resumed", testOwner) != 0 || len(f.source.inputs) != 0 {
			t.Fatal("access loss did not hold both directions or produced duplicate pause notices")
		}
		left.Store(false)
		<-r.output.Reader.Done
		if f.links.seq.Load() != 1 || f.count("paused Telegram output", testOwner) != 1 ||
			f.count("has resumed", testOwner) != 1 || r.deliveryDelay.Load() != nil {
			t.Fatal("access recovery did not automatically deliver and notify exactly once")
		}
	})
}

func TestTelegramOutputRetryDoesNotCrossReplacementLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "pending old output"))
		w := f.worker
		f.reply = func(input sendMessage) (*http.Response, error) {
			if strings.HasSuffix(input.Text, "pending old output") {
				replacement := "replacement-generation"
				f.links.generation.Store(&replacement)
				return nil, context.DeadlineExceeded
			}
			return nil, nil
		}
		w.checkLinkedChat(testGroup)
		<-w.room(testGroup).output.Reader.Done
		if f.count("pending old output", testGroup) != 1 || f.links.seq.Load() != 0 {
			t.Fatal("unconfirmed output replayed into a replacement link")
		}
	})
}

func TestTelegramUnconfirmedDocumentAutomaticallyRetriesBeforeLaterOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, fileExportEvent(), agentText(2, "after document"))
		w := f.worker
		f.source.current.SessionID = "sandbox"
		w.service.deps.Exports = &exportFixture{open: true, read: func(string, conversation.FileExportRef, int64) ([]byte, error) {
			return []byte("data"), nil
		}}
		attempts := 0
		w.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
				return f.request(r)
			}
			checkDocumentRequest(t, r, attempts > 0)
			attempts++
			if f.links.seq.Load() != 0 || f.count("after document", testGroup) != 0 {
				t.Fatal("unconfirmed document did not hold the checkpoint")
			}
			if attempts == 1 {
				return nil, errors.New("lost document acknowledgement")
			}
			return botOK(message{ID: 73, Chat: chat{ID: testGroup}, Document: &document{fileID: fileID{ID: "uploaded"}}})
		})
		w.checkLinkedChat(testGroup)
		<-w.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 2 || attempts != 2 || f.count("after document", testGroup) != 1 {
			t.Fatal("automatic document retry did not drain ordered output")
		}
	})
}
