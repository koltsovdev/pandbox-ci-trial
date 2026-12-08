package telegram

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestPollHoldsAcknowledgementBehindUnsettledUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var completeFirst func()
		var delivered []int64
		var offsets []int64
		api := pollFunc(func(call pollCall) ([]update, error) {
			offsets = append(offsets, call.offset)
			switch len(offsets) {
			case 1:
				return []update{{ID: 9}, {ID: 10}}, nil
			case 2:
				completeFirst()
				return []update{{ID: 9}, {ID: 10}}, nil
			default:
				return nil, apiRefusal{code: 409}
			}
		})
		err := poll(t.Context(), api, func() {}, func(update update) {
			delivered = append(delivered, update.ID)
			if update.ID == 9 {
				completeFirst = update.settled
			} else {
				update.settled()
			}
		})
		if err != (apiRefusal{code: 409}) || !slices.Equal(offsets, []int64{0, 0, 11}) || !slices.Equal(delivered, []int64{9, 10}) {
			t.Fatalf("acknowledged or redispatched an unsettled prefix: offsets %v, dispatches %v, error %v", offsets, delivered, err)
		}
	})
}

type replayInputFixture struct {
	*outputSource
	seen       map[string]conversation.SendRequest
	attempts   int
	recovering bool
	t          *testing.T
}

func (s *replayInputFixture) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	s.attempts++
	if s.recovering {
		s.recovering = false
		return conversation.Message{}, conversation.ErrRecovering
	}
	if earlier, found := s.seen[request.IdempotencyKey]; found {
		if request.OwnerID != earlier.OwnerID || request.ConversationID != earlier.ConversationID || request.Text != earlier.Text ||
			!slices.Equal(request.Attachments, earlier.Attachments) {
			s.t.Error("a replay changed the durably admitted input")
		}
		return conversation.Message{}, nil
	}
	s.seen[request.IdempotencyKey] = request
	return s.outputSource.SendMessage(ctx, request)
}

func TestTelegramRestartReplaysQueuedTextAndPartialAlbum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, _, _ := attachmentFixture(t)
		source := &replayInputFixture{outputSource: first.source, seen: make(map[string]conversation.SendRequest), t: t}
		first.worker.service.deps.Conversations = source
		album := attachmentUpdate(12, "album-restart")
		album.ID, album.Message.Caption = 2, "two attachments"
		retained := []update{
			{ID: 1, Message: &message{ID: 11, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner}, Text: "queued text"}},
			album,
		}
		var firstAck int64
		firstDone := launchFixturePoll(first.worker, pollFunc(func(call pollCall) ([]update, error) {
			if call.offset < 0 {
				t.Error("startup discarded Telegram's backlog")
				return nil, apiRefusal{code: 409}
			}
			if call.offset > 0 {
				// Simulate a stop before Telegram receives the acknowledgement.
				firstAck = call.offset
				<-first.worker.ctx.Done()
				return nil, first.worker.ctx.Err()
			}
			return slices.Clone(retained), nil
		}))
		synctest.Wait()
		if firstAck != 2 || len(first.source.inputs) != 1 || first.source.inputs[0].Text != "queued text" {
			t.Errorf("text was lost or the partial album was acknowledged: offset %d, inputs %v", firstAck, first.source.inputs)
		}
		first.worker.cancel()
		<-firstDone
		first.worker.tasks.Wait()

		next, downloads, _ := attachmentFixture(t)
		next.worker.service.deps.Conversations = source
		source.recovering = true
		last := attachmentUpdate(13, "album-restart")
		last.ID, last.Message.Document.ID = 3, "second-file"
		retained = append(retained, last)
		var acknowledged atomic.Int64
		nextDone := launchFixturePoll(next.worker, pollFunc(func(call pollCall) ([]update, error) {
			if call.offset < 0 {
				t.Error("restart discarded Telegram's backlog")
				return nil, apiRefusal{code: 409}
			}
			acknowledged.Store(call.offset)
			if call.offset >= 4 {
				return nil, apiRefusal{code: 409}
			}
			return slices.DeleteFunc(slices.Clone(retained), func(update update) bool { return update.ID < call.offset }), nil
		}))
		defer func() { next.worker.cancel(); <-nextDone }()
		synctest.Wait()
		if offset := acknowledged.Load(); offset != 0 {
			t.Errorf("a recovering room advanced the provider offset to %d", offset)
		}
		time.Sleep(roomUpdateRetry + albumQuietWindow + 2*unsettledPollInterval)
		synctest.Wait()
		if offset := acknowledged.Load(); offset != 4 || source.attempts != 4 || len(source.inputs) != 2 || !slices.Equal(*downloads, []string{"telegram-file", "second-file"}) {
			t.Fatalf("restart did not finish exactly one text and one album: offset %d, attempts %d, inputs %v, downloads %v",
				offset, source.attempts, source.inputs, *downloads)
		}
		if input := source.inputs[1]; input.Text != "two attachments" || len(input.Attachments) != 2 {
			t.Fatalf("restarted album lost its caption or an attachment: %+v", input)
		}
	})
}

func launchFixturePoll(w *worker, api updateClient) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = poll(w.ctx, api, func() {}, w.handle)
	}()
	return done
}
