package mattermost

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	mattermostPostInterval       = time.Second / 5
	membershipRecheckPeriod      = 10 * time.Second
	clientConfigRetryInterval    = 5 * time.Second
	outputAuthorityRetryInterval = time.Second
)

// Replay progress is separate from Link so room actions always compare
// identities, including while another goroutine advances the checkpoint.
type roomCheckpoints struct {
	store Links
	link  Link
	// The synchronous resume/seed read passes the snapshot to the new sender.
	loaded *OutputThreads
}

func (c roomCheckpoints) LoadCheckpoint(ctx context.Context) (delivery.Checkpoint, error) {
	saved, err := c.store.MattermostCheckpoint(ctx, c.link)
	if err == nil && c.loaded != nil {
		*c.loaded = saved.Threads
	}
	return saved.Checkpoint, err
}

func (c roomCheckpoints) CompareAndAdvance(ctx context.Context, previous delivery.Checkpoint, seq uint64) (bool, error) {
	return c.store.AdvanceMattermostCheckpoint(ctx, c.link, previous, seq, nil)
}

func (w *worker) deliveryReader(checkpoints roomCheckpoints) delivery.Reader {
	return delivery.Reader{OwnerID: w.owner, ConversationID: checkpoints.link.ConversationID,
		Source: w.service.deps.Conversations, Checkpoints: checkpoints}
}

func (w *worker) replayRoom(reader *roomReader, checkpoints roomCheckpoints, checkpoint OutputCheckpoint, recovery *outputRecovery) error {
	ctx := reader.Context
	config, err := w.client.clientConfig(ctx)
	for err != nil && wait(ctx, clientConfigRetryInterval) {
		config, err = w.client.clientConfig(ctx)
	}
	if err != nil {
		return err
	}
	w.recordIdentityFlags(config.identity)
	clockCtx, stopClocks := context.WithCancel(ctx)
	authority := outputAuthority{worker: w, checkpoints: checkpoints,
		generation: checkpoint.Generation, owner: w.boundUser()}
	sender := &eventSender{worker: w, channelID: checkpoints.link.ChannelID, postLimit: config.postLimit,
		pacer: w.outputPacer, checkLink: authority.checkAttempt,
		routes: &reader.Data, partnerPosts: w.service.partnerBindings(checkpoints.link, checkpoint.Generation),
		generation: checkpoint.Generation, filesDisabled: config.fileAttachmentsDisabled,
		recovery: recovery, toolClockCtx: clockCtx,
		checkFileRoom: w.fileRoomCheck(checkpoints.link.ConversationID), checkFileLink: authority.checkIdentity}
	sender.restoreThreads(checkpoint.Threads, authority.owner)
	replay := w.deliveryReader(checkpoints)
	recoveryCursor := &recoveryCheckpoints{roomCheckpoints: checkpoints, authority: &authority, recovery: recovery,
		sender: sender, seq: checkpoint.Seq}
	replay.Checkpoints = recoveryCursor
	replay.OnDeferred = func(blocked *delivery.Blocked) { recovery.recordBlocked(w, blocked) }
	replay.Sink = replaySink{eventSender: sender, writes: &recovery.writes,
		key: deliveryWriteKey{link: checkpoints.link, generation: checkpoint.Generation, botID: w.config.BotID}}
	err = w.runOutput(ctx, replay, recoveryCursor, checkpoint.Checkpoint)
	stopClocks()
	sender.toolClocks.Wait()
	if errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) {
		w.service.outputRecoveries.CompareAndDelete(checkpoints.link, recovery)
		if value, ok := w.chans.Load(checkpoints.link.ChannelID); ok {
			value.(*room).outputRecovery.CompareAndSwap(recovery, nil)
		}
	}
	return err
}

// The reader is sequential. Its authorization check never takes room.mu,
// which is held by callers that stop and join the reader.
type outputAuthority struct {
	worker      *worker
	checkpoints roomCheckpoints
	generation  string
	owner       string
	verifiedTo  atomic.Int64
}

func (a *outputAuthority) checkAttempt(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	return a.checkOnce(readCtx)
}

func (a *outputAuthority) check(ctx context.Context) error {
	for ctx.Err() == nil {
		err := a.checkAttempt(ctx)
		if err == nil || errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) || outputAccessReason(err) != "" {
			return err
		}
		if !wait(ctx, outputAuthorityRetryInterval) {
			break
		}
	}
	return ctx.Err()
}

func (a *outputAuthority) checkOnce(ctx context.Context) error {
	if err := a.checkIdentity(ctx); err != nil {
		return err
	}
	if time.Now().UnixNano() < a.verifiedTo.Load() {
		return nil
	}
	allowed, err := a.worker.roomMembership(ctx, a.checkpoints.link.ChannelID, a.owner)
	if allowed {
		a.verifiedTo.Store(time.Now().Add(membershipRecheckPeriod).UnixNano())
		return nil
	}
	if outputAccessReason(err) != "" || err == nil {
		return errors.Join(errRoomAccessDenied, err)
	}
	return err
}

// Only the link generation is used here. A cursor advance does not change
// room membership or the identity of a presence observer.
func (a *outputAuthority) checkIdentity(ctx context.Context) error {
	if !a.worker.authorizedDelivery(ctx, a.owner) {
		return errRoomAccessDenied
	}
	current, err := a.checkpoints.store.MattermostLinkGeneration(ctx, a.checkpoints.link)
	if err != nil {
		return err
	}
	if current != a.generation {
		return delivery.ErrLinkChanged
	}
	return nil
}
