package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramSaturatedRoomDoesNotStallPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		var probes atomic.Int64
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(req.URL.Path, "/getChatMember") {
				return f.request(req)
			}
			var input struct {
				ChatID int64 `json:"chat_id"`
				UserID int64 `json:"user_id"`
			}
			_ = json.NewDecoder(req.Body).Decode(&input)
			status := "member"
			if input.ChatID == testGroup {
				if input.UserID == testOwner {
					probes.Add(1)
					return botResponse(400, map[string]any{"ok": false, "error_code": 400})
				}
			} else if input.UserID == testBot {
				status = "administrator"
			}
			return botOK(chatMember{User: user{ID: input.UserID}, Status: status})
		})
		const saturated = 40
		const healthy = 110
		var retained []update
		for id := int64(1); id <= saturated+healthy; id++ {
			room, body := testGroup, "cannot verify membership"
			if id > saturated {
				room, body = -id, "/new"
			}
			retained = append(retained, update{ID: id, Message: &message{
				ID: id, Chat: chat{ID: room, Type: chatSupergroup}, From: &user{ID: testOwner}, Text: body,
			}})
		}
		var offset, polls atomic.Int64
		done := launchFixturePoll(w, pollFunc(func(call pollCall) ([]update, error) {
			offset.Store(call.offset)
			polls.Add(1)
			if call.offset > int64(len(retained)) {
				return nil, apiRefusal{code: 409}
			}
			start := max(0, int(call.offset)-1)
			return slices.Clone(retained[start:min(start+call.limit, len(retained))]), nil
		}))
		defer func() { w.cancel(); <-done }()
		time.Sleep(750 * time.Millisecond)
		synctest.Wait()
		healthyReply := slices.ContainsFunc(retained[saturated:updateBatchSize], func(event update) bool {
			return f.count("set the switches, then Next.", event.Message.Chat.ID) == 1
		})
		if !healthyReply || offset.Load() != 0 || polls.Load() != 1 {
			t.Fatalf("a full room starved other chats or a full poll window was refetched: offset %d, polls %d", offset.Load(), polls.Load())
		}
		time.Sleep(90 * time.Second)
		synctest.Wait()
		if got := offset.Load(); got != saturated+healthy+1 || len(f.source.inputs) != 0 || probes.Load() != saturated*roomUpdateTries {
			t.Fatalf("unverifiable room prevented the backlog settling: offset %d, inputs %d, probes %d", got, len(f.source.inputs), probes.Load())
		}
		for id := int64(saturated + 1); id <= saturated+healthy; id++ {
			if count := f.count("set the switches, then Next.", -id); count != 1 {
				t.Errorf("healthy chat %d received %d replies", -id, count)
			}
		}
		if got := f.count("Pandbox could not confirm your access", testOwner); got != saturated {
			t.Errorf("the owner received %d notices for %d undelivered messages", got, saturated)
		}
	})
}

type inputACKSource struct {
	*outputSource
	attempts []conversation.SendRequest
	count    atomic.Int64
	failures int
	failure  error
}

func (s *inputACKSource) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	s.attempts = append(s.attempts, request)
	if s.count.Add(1) <= int64(s.failures) {
		if s.failure != nil {
			return conversation.Message{}, s.failure
		}
		return conversation.Message{}, conversation.ErrUnconfirmed
	}
	return s.outputSource.SendMessage(ctx, request)
}

func TestTelegramInputReportsExhaustedBackpressure(t *testing.T) {
	for _, tc := range []struct {
		name, notice string
		failure      error
	}{
		{"inbox full", "the inbox is still full. Send the message again when there is room.", conversation.ErrInboxFull},
		{"storage backlog", "Pandbox is still waiting to save conversation events. Send the message again later.", conversation.ErrBacklog},
		{"recovering", "Pandbox is still restoring the conversation. Send the message again later.", conversation.ErrRecovering},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				source := &inputACKSource{outputSource: f.source, failures: roomUpdateTries, failure: tc.failure}
				f.worker.service.deps.Conversations = source
				<-dispatchRoomCommand(f.worker, telegramCommand(42, time.Now(), "review these changes"))
				if source.count.Load() != roomUpdateTries || len(source.inputs) != 0 || len(f.posted) != 2 {
					t.Fatalf("attempts=%d, inputs=%v, replies=%+v", source.count.Load(), source.inputs, f.posted)
				}
				if !strings.HasSuffix(f.posted[0].Text, "A retry is in progress.") ||
					f.posted[1].Text != "Not delivered to Codex: "+tc.notice ||
					f.posted[1].Reply == nil || f.posted[1].Reply.MessageID != 42 {
					t.Fatalf("unexpected feedback after exhaustion: %+v", f.posted)
				}
			})
		})
	}
}

type replacingInputLinks struct {
	*testLinks
	replacement atomic.Pointer[Link]
}

func (s *replacingInputLinks) TelegramLink(ctx context.Context, owner string, bot, chat int64) (Link, error) {
	if replaced := s.replacement.Load(); replaced != nil {
		return *replaced, nil
	}
	return s.testLinks.TelegramLink(ctx, owner, bot, chat)
}

func (s *replacingInputLinks) TelegramCheckpoint(ctx context.Context, link Link) (delivery.Checkpoint, error) {
	if replaced := s.replacement.Load(); replaced != nil {
		if link != *replaced {
			return delivery.Checkpoint{}, delivery.ErrLinkChanged
		}
		return delivery.Checkpoint{Generation: "replacement-generation", Seeded: true}, nil
	}
	return s.testLinks.TelegramCheckpoint(ctx, link)
}

func TestTelegramUnconfirmedInputRetriesOnlyTheOriginalAdmission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		relink   string
		attempts int
	}{
		{name: "same key confirmed", failures: 1, attempts: 2},
		{name: "retry budget exhausted", failures: 99, attempts: roomUpdateTries},
		{name: "conversation replaced", failures: 1, relink: "conversation", attempts: 1},
		{name: "generation replaced", failures: 1, relink: "generation", attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				source := &inputACKSource{outputSource: f.source, failures: tc.failures}
				w.service.deps.Conversations = source
				links := &replacingInputLinks{testLinks: f.links}
				w.service.deps.Links = links
				var settled atomic.Bool
				w.handle(update{Message: &message{
					ID: 42, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner}, Text: "the original input",
				}, settled: func() { settled.Store(true) }})
				synctest.Wait()
				if settled.Load() || source.count.Load() != 1 {
					t.Fatalf("unconfirmed input settled before its retry: %v, %d", settled.Load(), source.count.Load())
				}
				if tc.relink != "" {
					replacement := f.links.link
					if tc.relink == "conversation" {
						replacement.ConversationID = "replacement"
					}
					links.replacement.Store(&replacement)
				}
				time.Sleep(5 * time.Second)
				synctest.Wait()
				if !settled.Load() || source.count.Load() != int64(tc.attempts) {
					t.Fatalf("input settlement = %v, attempts = %d", settled.Load(), source.count.Load())
				}
				for _, attempt := range source.attempts {
					wantKey := fmt.Sprintf("telegram:%d:%d:message:42", testBot, testGroup)
					if attempt.IdempotencyKey != wantKey || attempt.ConversationID != "conversation" || attempt.Text != "the original input" {
						t.Fatalf("changed input on retry: %+v", attempt)
					}
				}
				wantConfirmed, wantPrivate, wantGroup := 0, 0, 0
				switch {
				case tc.relink != "":
					wantPrivate = 1
				case tc.failures == 1:
					wantConfirmed = 1
				default:
					wantGroup = 1
				}
				outcome := "Check its delivery in Pandbox before resending."
				if len(source.inputs) != wantConfirmed || f.count(outcome, testOwner) != wantPrivate ||
					f.count(outcome, testGroup) != wantGroup ||
					f.count("Pandbox has not confirmed this message to Codex yet. A retry is in progress.", testGroup) != 1 ||
					f.posted[0].Reply == nil || f.posted[0].Reply.MessageID != 42 {
					t.Fatalf("a retry reported the wrong outcome or addressed the wrong chat: %+v", f.posted)
				}
				for _, posted := range f.posted {
					t.Logf("Input feedback: %s", posted.Text)
				}
			})
		})
	}
}

func TestTelegramInputHonorsMembershipRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		start := time.Now()
		var probeCount atomic.Int64
		var probes []time.Duration
		source := &inputACKSource{outputSource: f.source}
		w.service.deps.Conversations = source
		f.ownerProbe = func() (*http.Response, error) {
			probes = append(probes, time.Since(start))
			if probeCount.Add(1) == 1 {
				return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 5}})
			}
			return nil, nil
		}
		var settled atomic.Bool
		w.handle(update{Message: &message{
			ID: 7, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner}, Text: "after access returns",
		}, settled: func() { settled.Store(true) }})
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if settled.Load() || probeCount.Load() != 1 || source.count.Load() != 0 {
			t.Fatal("the update was acknowledged or dispatched before Retry-After")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !settled.Load() {
			t.Fatal("the update has not settled")
		}
		if len(f.source.inputs) != 1 || len(probes) < 2 || probes[1] < 5*time.Second {
			t.Fatalf("expected a confirmed input after Retry-After, got probes %v, inputs %d", probes, len(f.source.inputs))
		}
	})
}

func TestTelegramRetryRecordsConfirmedAccessLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		source := &inputACKSource{outputSource: f.source, failures: 1}
		w.service.deps.Conversations = source
		var left, settled atomic.Bool
		f.ownerProbe = func() (*http.Response, error) {
			if left.Load() {
				return botOK(chatMember{User: user{ID: testOwner}, Status: "left"})
			}
			return nil, nil
		}
		w.handle(update{Message: &message{
			ID: 42, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner}, Text: "waiting for acknowledgement",
		}, settled: func() { settled.Store(true) }})
		synctest.Wait()
		if source.count.Load() != 1 || settled.Load() {
			t.Fatal("expected an unresolved send")
		}
		left.Store(true)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if !settled.Load() || source.count.Load() != 1 || f.count("paused Telegram output", testOwner) != 1 {
			t.Fatalf("confirmed access loss did not pause output: settled=%t attempts=%d", settled.Load(), source.count.Load())
		}
		left.Store(false)
		w.checkLinkedChat(testGroup)
		if f.count("has resumed", testOwner) != 1 {
			t.Fatal("the verified recovery did not send the private resumed notice")
		}
	})
}

func TestTelegramLongCooldownDoesNotAcknowledgeQueuedInput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryAfter int
		wantInputs int
	}{
		{name: "two minute cooldown", retryAfter: 120, wantInputs: 3},
		{name: "beyond the wait budget", retryAfter: 600, wantInputs: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				source := &inputACKSource{outputSource: f.source}
				w.service.deps.Conversations = source
				var probes, settled atomic.Int64
				f.ownerProbe = func() (*http.Response, error) {
					if probes.Add(1) == 1 {
						return botResponse(429, map[string]any{"ok": false, "error_code": 429,
							"parameters": map[string]int{"retry_after": tc.retryAfter}})
					}
					return nil, nil
				}
				for id := int64(1); id <= 3; id++ {
					w.handle(update{Message: &message{
						ID: id, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner},
						Text: fmt.Sprintf("queued input %d", id),
					}, settled: func() { settled.Add(1) }})
				}
				if tc.wantInputs > 0 {
					time.Sleep(119 * time.Second)
					synctest.Wait()
					if settled.Load() != 0 || probes.Load() != 1 || source.count.Load() != 0 {
						t.Fatalf("the provider cooldown replayed or acknowledged input early: settled=%d probes=%d inputs=%d",
							settled.Load(), probes.Load(), source.count.Load())
					}
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if settled.Load() != 3 || source.count.Load() != int64(tc.wantInputs) {
					t.Fatalf("settled=%d attempts=%d, want 3 settled and %d delivered", settled.Load(), source.count.Load(), tc.wantInputs)
				}
				if tc.wantInputs == 0 && probes.Load() != 1 {
					t.Fatalf("an over-budget cooldown triggered %d provider probes", probes.Load())
				}
				if tc.wantInputs == 0 && f.count("Telegram is rate-limiting the chat.", testOwner) != 3 {
					t.Fatalf("the owner did not receive three rate-limit notices: %+v", f.posted)
				}
				for id := int64(1); id <= 3; id++ {
					if tc.wantInputs > 0 {
						if got := f.source.inputs[id-1].Text; got != fmt.Sprintf("queued input %d", id) {
							t.Fatalf("out-of-order input %q", got)
						}
					}

				}
			})
		})
	}
}

type inputRefusalFixture struct{ *outputSource }

func (f inputRefusalFixture) SendMessage(context.Context, conversation.SendRequest) (conversation.Message, error) {
	return conversation.Message{}, conversation.ErrMessageTooLarge
}

func TestTelegramConfirmedInputRefusalRepliesToSourceOrUsesNamedDM(t *testing.T) {
	for _, denyReply := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := setupChatFixture(t)
			w := f.worker
			w.service.deps.Conversations = inputRefusalFixture{f.source}
			if denyReply {
				f.reply = func(post sendMessage) (*http.Response, error) {
					if post.ChatID == testGroup {
						return botRefusal(400, 400, "Bad Request: message to be replied not found")
					}
					return nil, nil
				}
			}
			source := telegramCommand(17, time.Now(), "input too large for the agent")
			source.Chat.Title = "Release engineering"
			<-dispatchRoomCommand(w, source)
			want := "Not delivered to Codex: the message is too large for one input of the agent."
			if len(f.posted) == 0 || f.posted[0].Reply == nil || f.posted[0].Reply.MessageID != source.ID || f.posted[0].Text != want {
				t.Fatalf("refusal was not an exact source reply: %+v", f.posted)
			}
			wantDMs := 0
			if denyReply {
				wantDMs = 1
			}
			if got := f.count("Message in “Release engineering”. "+want, testOwner); got != wantDMs {
				t.Fatalf("private notices=%d, want %d: %+v", got, wantDMs, f.posted)
			}
			for _, post := range f.posted {
				t.Logf("Input refusal: %s", post.Text)
			}
		})
	}
}
