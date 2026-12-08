package mattermost

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type roomReader = delivery.ActiveReader[threadRoutes]

// The caller holds room.mu while comparing or replacing readers.
func (w *worker) resumeReader(ctx context.Context, r *room, link Link) error {
	return w.resumeRoom(ctx, r, link, conversation.Snapshot{})
}

func (w *worker) resumeRoom(ctx context.Context, r *room, link Link, created conversation.Snapshot) error {
	owner := w.boundUser()
	if owner == "" || link.Instance != w.server || link.ChannelID != r.id {
		return errRoomAccessDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	roomAccess := w.checkRoomAccess(ctx, r)
	checkpoints := roomCheckpoints{store: w.service.deps.Links, link: link}
	var threads OutputThreads
	startup := checkpoints
	startup.loaded = &threads
	var recovery *outputRecovery
	err := r.output.Resume(ctx, delivery.RoomResume[threadRoutes]{
		Parent: w.ctx,
		Replay: w.deliveryReader(startup),
		Launch: w.launch,
		Run: func(reader *roomReader, checkpoint delivery.Checkpoint) error {
			return w.replayRoom(reader, checkpoints, OutputCheckpoint{Checkpoint: checkpoint, Threads: threads}, recovery)
		},
		OnCheckpoint: func(checkpoint delivery.Checkpoint) {
			recovery = w.recoveryFor(link, checkpoint.Generation, owner)
			r.outputRecovery.Store(recovery)
			if roomAccess == nil {
				w.resumePresence(r, checkpoints, checkpoint.Generation, created)
			}
		},
		OnLinkChanged: func() {
			r.stopPresence()
			w.clearOutputRecovery(r)
			w.service.partnerPosts.Delete(link)
		},
	})
	if errors.Is(err, delivery.ErrReaderStopped) {
		return errRoomAccessDenied
	}
	if err == nil && created.ID != "" {
		return roomAccess
	}
	return err
}

// Legacy links must establish their cursor before input, even when the
// Mattermost reader cannot post or has not started.
func (w *worker) prepareLinkedInput(ctx context.Context, link Link) error {
	checkpoints := roomCheckpoints{store: w.service.deps.Links, link: link}
	checkpoint, err := checkpoints.LoadCheckpoint(ctx)
	if err != nil {
		return err
	}
	_, err = w.deliveryReader(checkpoints).Prepare(ctx, checkpoint)
	return err
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Mattermost advertises its post size limit in runes.
func splitAnswer(prefix, text string, limit int) []string {
	width := limit - len([]rune(prefix))
	if width < 1 {
		return nil
	}
	runes := []rune(text)
	var parts []string
	for len(runes) > 0 {
		size := min(len(runes), width)
		parts = append(parts, string(runes[:size]))
		runes = runes[size:]
	}
	return parts
}
