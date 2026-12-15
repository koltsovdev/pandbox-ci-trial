package telegram

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const outputAccessProbe = 5 * time.Second
const outputRetryMax = time.Minute

type outputDelay struct {
	linkedRoom
	seq     uint64
	class   string
	failure writeFailure
}

type accessEpisode struct {
	mu        sync.Mutex
	notified  bool
	retryLoss time.Time
}

type outputCheckpoints struct {
	linkCheckpoints
	room      *room
	target    linkedRoom
	recovered func(context.Context)
}

// A marked create can settle only its own provider post. Rate limits and
// failures before dispatch leave the post pending for availability recovery.
func (s *outputSink) finishMarkedCreate(seq uint64, marked bool, result delivery.Result) delivery.Result {
	if !marked || seq == 0 {
		return result
	}
	var reason string
	switch {
	case result.Outcome == delivery.Unconfirmed:
		reason = "unconfirmed"
	case result.Outcome == delivery.Refused && result.Permanent:
		reason = "payload_refused"
	default:
		return result
	}
	s.worker.service.deps.Logger.Warn("Telegram delivery recovery settled without confirmation",
		"event_seq", seq, "reason", reason)
	result.Outcome, result.Err, result.Permanent = delivery.Skipped, nil, false
	return result
}

func (c outputCheckpoints) LoadCheckpoint(ctx context.Context) (delivery.Checkpoint, error) {
	cp, err := c.linkCheckpoints.LoadCheckpoint(ctx)
	if err == nil && cp.Generation == c.target.generation {
		c.settledThrough(ctx, cp.Seq)
	}
	return cp, err
}

func (c outputCheckpoints) CompareAndAdvance(ctx context.Context, cp delivery.Checkpoint, seq uint64) (bool, error) {
	advanced, err := c.linkCheckpoints.CompareAndAdvance(ctx, cp, seq)
	if err == nil && advanced {
		c.settledThrough(ctx, seq)
	}
	return advanced, err
}

func (c outputCheckpoints) settledThrough(ctx context.Context, seq uint64) {
	if waiting := c.room.deliveryDelay.Load(); waiting != nil && waiting.linkedRoom == c.target && waiting.seq <= seq {
		if c.room.deliveryDelay.CompareAndSwap(waiting, nil) {
			c.recovered(ctx)
		}
	}
}

func (w *worker) retryOutput(ctx context.Context, r *room, target linkedRoom, replay delivery.Reader, checkpoint delivery.Checkpoint) error {
	var seq uint64
	var delay time.Duration
	for ctx.Err() == nil {
		err := replay.Run(ctx, checkpoint)
		var blocked *delivery.Blocked
		var moved chatMigrated
		if ctx.Err() != nil || !errors.As(err, &blocked) || errors.Is(err, delivery.ErrLinkChanged) ||
			errors.As(err, &moved) {
			return err
		}
		if blocked.Seq != seq {
			seq, delay = blocked.Seq, 0
		}
		w.recordOutputDelay(r, target, blocked)
		if errors.Is(err, delivery.ErrUnsupported) {
			return err
		}
		delay = min(max(time.Second, delay*2), outputRetryMax)
		nextDelay := delay
		if errors.Is(err, errAccessDenied) {
			w.noteOutputAccess(ctx, target, true)
			nextDelay = max(delay, outputAccessProbe)
		}
		if after, ok := inputRetryAfter(err); ok {
			nextDelay = max(nextDelay, after)
		}
		if !wait(ctx, nextDelay) {
			return ctx.Err()
		}
		checkpoint, err = w.refreshOutput(ctx, r, target, replay.Checkpoints, nextDelay)
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (w *worker) recordOutputDelay(r *room, target linkedRoom, blocked *delivery.Blocked) {
	state := &outputDelay{linkedRoom: target, seq: blocked.Seq, class: outputFailureClass(blocked)}
	_ = errors.As(blocked.Err, &state.failure)
	if previous := r.deliveryDelay.Swap(state); previous == nil || *previous != *state {
		w.service.deps.Logger.Warn("Telegram output is waiting to deliver a conversation event",
			"event_seq", blocked.Seq, "class", state.class, "operation", state.failure.operation,
			"cause", string(state.failure.class), "upstream_status", state.failure.status)
	}
}

func (w *worker) refreshOutput(ctx context.Context, r *room, target linkedRoom, checkpoints delivery.Checkpoints, initialDelay time.Duration) (delivery.Checkpoint, error) {
	delay := max(outputAccessProbe, min(initialDelay, outputRetryMax))
	for ctx.Err() == nil {
		read, stop := context.WithTimeout(ctx, requestTimeout)
		cp, err := checkpoints.LoadCheckpoint(read)
		if err == nil && cp.Generation != target.generation {
			err = delivery.ErrLinkChanged
		}
		if err == nil {
			err = w.access(read, r.id, w.bound.Load())
			if errors.Is(err, errAccessDenied) {
				w.noteOutputAccess(ctx, target, true)
			}
		}
		stop()
		var moved chatMigrated
		if err == nil || errors.Is(err, ErrNoLink) || errors.Is(err, delivery.ErrLinkChanged) || errors.As(err, &moved) {
			return cp, err
		}
		waitFor := delay
		if after, ok := inputRetryAfter(err); ok {
			waitFor = max(waitFor, after)
		}
		if !wait(ctx, waitFor) {
			break
		}
		delay = min(delay*2, outputRetryMax)
	}
	return delivery.Checkpoint{}, ctx.Err()
}

func outputFailureClass(blocked *delivery.Blocked) string {
	var rate delivery.RateLimited
	var refusal apiRefusal
	switch {
	case errors.Is(blocked.Err, errAccessDenied), errors.Is(blocked.Err, errAccessUnknown):
		return "access"
	case errors.As(blocked.Err, &rate):
		return "rate limit"
	case blocked.Outcome == delivery.Unconfirmed:
		return "unconfirmed delivery"
	case errors.As(blocked.Err, &refusal) && refusal.code == http.StatusBadRequest:
		return "content refusal"
	case blocked.Outcome == delivery.Delivered:
		return "checkpoint"
	default:
		return "delivery failure"
	}
}

func (w *worker) noteOutputAccess(parent context.Context, target linkedRoom, lost bool) {
	owner := w.bound.Load()
	if target.link.ChatID >= 0 || owner <= 0 {
		return
	}
	episodes := &w.service.accessEpisodes
	value, exists := episodes.Load(target)
	if !exists && !lost {
		return
	}
	ctx, stop := context.WithTimeout(parent, requestTimeout)
	defer stop()
	check := func(ctx context.Context) error {
		cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, target.link)
		if err == nil && (cp.Generation != target.generation || owner != w.bound.Load() || w.ctx.Err() != nil) {
			err = delivery.ErrLinkChanged
		}
		return err
	}
	if err := check(ctx); err != nil {
		if exists && (errors.Is(err, ErrNoLink) || errors.Is(err, delivery.ErrLinkChanged)) {
			episodes.CompareAndDelete(target, value)
		}
		return
	}
	if !exists {
		value, _ = episodes.LoadOrStore(target, &accessEpisode{})
	}
	episode := value.(*accessEpisode)
	episode.mu.Lock()
	defer episode.mu.Unlock()
	if active, _ := episodes.Load(target); active != episode {
		return
	}
	if lost && (episode.notified || time.Now().Before(episode.retryLoss)) {
		return
	}
	name := w.accessNoticeRoom(ctx, target.link)
	text := "Pandbox paused Telegram output for " + name + " because access to the chat was lost."
	if !lost {
		text = "Telegram output for " + name + " has resumed."
	}
	err := w.send(ctx, w.room(owner), sendMessage{ChatID: owner, Text: cardPlainText.Replace(text)}, check)
	if lost {
		episode.notified, episode.retryLoss = err == nil, time.Now().Add(outputAccessProbe)
	} else if err == nil || errors.Is(err, ErrNoLink) || errors.Is(err, delivery.ErrLinkChanged) {
		episodes.CompareAndDelete(target, episode)
	}
}

func (w *worker) accessNoticeRoom(ctx context.Context, link Link) string {
	if current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID); err == nil && current.ID == link.ConversationID {
		if name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, current.SessionID); name != chatintegrations.UnnamedRoom {
			return name
		}
	}
	return "the linked Telegram group"
}
