package mattermost

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

type outputRecovery struct {
	link       Link
	generation string
	botID      string
	ownerID    string
	wake       chan struct{}
	writes     replayWrites
	access     atomic.Pointer[outputAccessEpisode]
	blocked    atomic.Pointer[blockedOutput]
	logged     map[string]bool // only the ordered reader uses this map
}

type blockedOutput struct {
	seq   uint64
	class string
}

const deliveryProofAttempts = 2

func (r *outputRecovery) deliveryBlocked() bool {
	return r != nil && r.blocked.Load() != nil
}

type outputAccessEpisode struct {
	reason          outputAccessLoss
	seq             uint64
	id              string
	noticeAttempted bool // used only by the ordered reader
	ownerNotified   bool
}

func (w *worker) recoveryFor(link Link, generation, owner string) *outputRecovery {
	recoveries := &w.service.outputRecoveries
	if value, ok := recoveries.Load(link); ok {
		recovery := value.(*outputRecovery)
		if recovery.generation == generation && recovery.botID == w.config.BotID && recovery.ownerID == owner {
			return recovery
		}
	}
	recovery := &outputRecovery{
		link: link, generation: generation, botID: w.config.BotID, ownerID: owner, wake: make(chan struct{}, 1),
		writes: replayWrites{recovering: true, receipts: make(map[deliveryWriteKey]*postReceipt),
			threadRoots: make(map[deliveryWriteKey]replayThread)},
	}
	recoveries.Store(link, recovery)
	return recovery
}

func (w *worker) wakeLinkedOutput(channelID string) {
	value, exists := w.chans.Load(channelID)
	if !exists {
		return
	}
	recovery := value.(*room).outputRecovery.Load()
	if recovery != nil && recovery.access.Load() != nil {
		select {
		case recovery.wake <- struct{}{}:
		default:
		}
	}
}

func (w *worker) clearOutputRecovery(r *room) {
	if recovery := r.outputRecovery.Swap(nil); recovery != nil {
		w.service.outputRecoveries.CompareAndDelete(recovery.link, recovery)
	}
}

func (w *worker) outputPauseReason(link Link) outputAccessLoss {
	if value, ok := w.service.outputRecoveries.Load(link); ok {
		if episode := value.(*outputRecovery).access.Load(); episode != nil {
			return episode.reason
		}
	}
	return ""
}

func (w *worker) outputPaused(link Link) bool {
	return w.outputPauseReason(link) != ""
}

func (r *outputRecovery) beginAccessPause(seq uint64, reason outputAccessLoss) *outputAccessEpisode {
	if episode := r.access.Load(); episode != nil {
		return episode
	}
	episode := &outputAccessEpisode{seq: seq, reason: reason, id: rand.Text()}
	r.access.Store(episode)
	return episode
}

func (w *worker) deliveryDM(ctx context.Context, a *outputAuthority, episode *outputAccessEpisode, resume bool) {
	if episode.reason == outputAccessUnauthorized || (!resume && episode.noticeAttempted) ||
		(resume && !episode.ownerNotified) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	if err := a.checkIdentity(ctx); err != nil {
		return
	}
	dm, err := w.client.openDeliveryDM(ctx, w.config.BotID, a.owner)
	if err != nil {
		return
	}
	ch, _ := w.client.channel(ctx, a.checkpoints.link.ChannelID)
	name := outputNoticeChannelName(a.checkpoints.link.ChannelID, ch.Name)
	kind, text := "pause", outputPauseNotice(name, episode.reason)
	if resume {
		kind, text = "resume", outputResumeNotice(name)
	}
	key := deliveryWriteKey{link: a.checkpoints.link, generation: a.generation, botID: w.config.BotID,
		seq: episode.seq, kind: kind, part: episode.id}
	p := markDeliveryPost(post{ChannelID: dm.ID, Message: text}, key.marker())
	err = w.outputPacer.Attempt(ctx, a.checkIdentity, func(ctx context.Context) error {
		created, err := w.client.createPost(ctx, p)
		if err == nil && (created.ID == "" || created.ChannelID != dm.ID) {
			return errResponse
		}
		return err
	})
	if !resume {
		episode.noticeAttempted = true
		episode.ownerNotified = err == nil
	}
	if err != nil && ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not send Mattermost output notice", "kind", kind, "error", err)
	}
}

func (r *outputRecovery) checkpoint(ctx context.Context, authority *outputAuthority, seq uint64) {
	r.writes.settledThrough(seq)
	if blocked := r.blocked.Load(); blocked != nil && seq >= blocked.seq {
		r.blocked.Store(nil)
		clear(r.logged)
	}
	episode := r.access.Load()
	if episode != nil && seq >= episode.seq {
		r.access.Store(nil)
		authority.worker.deliveryDM(ctx, authority, episode, true)
	}
}

func (r *outputRecovery) recordBlocked(w *worker, blocked *delivery.Blocked) {
	class := blockedOutputClass(blocked)
	previous := r.blocked.Swap(&blockedOutput{seq: blocked.Seq, class: class})
	if previous == nil || previous.seq != blocked.Seq {
		r.logged = make(map[string]bool)
	}
	operation, reason, status := providerFailure(blocked.Err)
	if operation == "" {
		operation = "deliver_event"
		if blocked.Outcome == delivery.Delivered {
			operation = "save_checkpoint"
		}
	}
	episode := class + "/" + operation + "/" + reason
	if !r.logged[episode] {
		r.logged[episode] = true
		w.service.deps.Logger.Warn("Mattermost output is waiting to deliver a conversation event",
			"channel", r.link.ChannelID, "event_seq", blocked.Seq, "class", class,
			"operation", operation, "reason_code", reason, "http_status", status)
	}
}

type providerWarning struct {
	operation string
	reason    string
	status    int
}

func (w *providerWarning) log(logger *slog.Logger, message, channel, fallbackOperation string, err error) {
	operation, reason, status := providerFailure(err)
	if operation == "" {
		operation = fallbackOperation
	}
	state := providerWarning{operation, reason, status}
	if state == *w {
		return
	}
	*w = state
	logger.Warn(message, "channel_id", channel, "operation", operation, "reason_code", reason, "http_status", status)
}

func providerFailure(err error) (operation, reason string, status int) {
	var call operationError
	var proof postProofUnavailable
	var httpStatus statusError
	switch {
	case errors.As(err, &call):
		operation = call.operation
	case errors.As(err, &proof):
		operation = "read_channel_posts"
	}
	switch {
	case errors.As(err, &httpStatus):
		return operation, "http_status", int(httpStatus)
	case errors.Is(err, errRequestTimeout) || errors.Is(err, context.DeadlineExceeded):
		return operation, "timeout", 0
	case errors.Is(err, errTransport):
		return operation, "transport", 0
	case errors.Is(err, errResponse) || errors.Is(err, errInputPage):
		return operation, "response_read", 0
	case errors.Is(err, errDeliveryProofWindow):
		return operation, "incomplete_history", 0
	default:
		return operation, "unavailable", 0
	}
}

func blockedOutputClass(blocked *delivery.Blocked) string {
	var refusal postContentRefusal
	var rate delivery.RateLimited
	var status statusError
	switch {
	case outputAccessReason(blocked.Err) != "":
		return "access"
	case errors.As(blocked.Err, &refusal):
		return "content refusal"
	case errors.As(blocked.Err, &rate):
		return "rate limit"
	case blocked.Outcome == delivery.Delivered:
		return "checkpoint"
	case errors.As(blocked.Err, &status) && status >= http.StatusInternalServerError:
		return "provider failure"
	case blocked.Outcome == delivery.Unconfirmed:
		return "unconfirmed delivery"
	default:
		return "delivery failure"
	}
}

type recoveryCheckpoints struct {
	roomCheckpoints
	authority *outputAuthority
	recovery  *outputRecovery
	sender    *eventSender
	seq       uint64
}

func (c *recoveryCheckpoints) LoadCheckpoint(ctx context.Context) (delivery.Checkpoint, error) {
	checkpoint, err := c.store.MattermostCheckpoint(ctx, c.link)
	if err == nil && checkpoint.Generation == c.recovery.generation {
		// A read at the same cursor must keep the previous attempt's render
		// state. A higher cursor can replace it once it covers that attempt.
		if checkpoint.Seq > c.seq && checkpoint.Seq >= c.recovery.writes.seq {
			c.sender.restoreThreads(checkpoint.Threads, c.authority.owner)
			c.seq = checkpoint.Seq
		}
		c.recovery.checkpoint(ctx, c.authority, checkpoint.Seq)
	}
	return checkpoint.Checkpoint, err
}

func (c *recoveryCheckpoints) CompareAndAdvance(ctx context.Context, previous delivery.Checkpoint, seq uint64) (bool, error) {
	threads := c.sender.threadSnapshot(c.authority.owner)
	advanced, err := c.store.AdvanceMattermostCheckpoint(ctx, c.link, previous, seq, &threads)
	if err == nil && advanced {
		c.seq = seq
		c.recovery.checkpoint(ctx, c.authority, seq)
	}
	return advanced, err
}

func (c *recoveryCheckpoints) refresh(ctx context.Context) (delivery.Checkpoint, error) {
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, restRequestTimeout)
		checkpoint, err := c.LoadCheckpoint(readCtx)
		cancel()
		if err == nil {
			if checkpoint.Generation != c.recovery.generation {
				return delivery.Checkpoint{}, delivery.ErrLinkChanged
			}
			return checkpoint, nil
		}
		if errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) {
			return delivery.Checkpoint{}, err
		}
		if !wait(ctx, outputAuthorityRetryInterval) {
			break
		}
	}
	return delivery.Checkpoint{}, ctx.Err()
}

func (w *worker) runOutput(ctx context.Context, replay delivery.Reader, checkpoints *recoveryCheckpoints, checkpoint delivery.Checkpoint) error {
	recovery, authority := checkpoints.recovery, checkpoints.authority
	var failedSeq uint64
	failures := 0
	for {
		err := replay.Run(ctx, checkpoint)
		var blocked *delivery.Blocked
		if ctx.Err() != nil || errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) ||
			errors.Is(err, delivery.ErrUnsupported) || errors.Is(err, errOutputSenderUnconfigured) ||
			errors.Is(err, errFileRoomClosed) || !errors.As(err, &blocked) {
			return err
		}
		if blocked.Seq != failedSeq {
			failedSeq, failures = blocked.Seq, 0
		}
		var proof postProofUnavailable
		if blocked.Seq == recovery.writes.seq && !recovery.writes.markedRecovery && errors.As(blocked.Err, &proof) {
			recovery.writes.proofFailures++
			if recovery.writes.proofFailures >= deliveryProofAttempts || errors.Is(proof, errDeliveryProofWindow) {
				recovery.writes.markedRecovery = true
				w.service.deps.Logger.Warn("Mattermost will retry unproven output with a possible duplicate mark",
					"channel", recovery.link.ChannelID, "event_seq", blocked.Seq)
			}
		}
		recovery.recordBlocked(w, blocked)
		failures = min(failures+1, 6)
		if reason := outputAccessReason(err); reason != "" {
			recovery.beginAccessPause(blocked.Seq, reason)
			authority.verifiedTo.Store(0)
		}
		episode := recovery.access.Load()
		delay, canWake := outputRetryDelay(episode != nil, failures, err)
		retryAt := time.Now().Add(delay)
		if episode != nil {
			w.deliveryDM(ctx, authority, episode, false)
		}
		var wake <-chan struct{}
		if canWake {
			wake = recovery.wake
		}
		if !waitForOutputRetry(ctx, wake, max(0, time.Until(retryAt))) {
			return ctx.Err()
		}
		checkpoint, err = checkpoints.refresh(ctx)
		if err != nil {
			return err
		}
	}
}
