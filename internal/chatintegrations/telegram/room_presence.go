package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	presenceReadInterval = time.Second
	presencePollInterval = 4 * time.Second
	presenceTimeout      = 5 * time.Second
)

type roomPresence struct {
	worker     *worker
	room       *room
	current    linkedRoom
	source     delivery.LiveStateSource
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
	pinChanges chan struct{}
}

// The caller holds the room lock. The observer owns no replay state and never
// takes this lock. Closing a link can stop it before touching the old pin.
func (w *worker) startPresence(ctx context.Context, r *room, link Link) {
	source, ok := w.service.deps.Conversations.(delivery.LiveStateSource)
	if !ok {
		return
	}
	checkpoint, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil {
		return
	}
	current := linkedRoom{link, checkpoint.Generation}
	if r.presence != nil && r.presence.current == current {
		select {
		case <-r.presence.done:
		default:
			return
		}
	}
	r.stopPresence()
	ctx, cancel := context.WithCancel(w.ctx)
	p := &roomPresence{worker: w, room: r, current: current, source: source,
		cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), pinChanges: make(chan struct{}, 1)}
	if w.launch(func() { p.run(ctx) }) {
		r.presence = p
	} else {
		cancel()
	}
}

func (r *room) stopPresence() {
	if r.presence != nil {
		r.presence.cancel()
		<-r.presence.done
		r.presence = nil
	}
}

func (p *roomPresence) refresh() {
	if p != nil {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
}

func (p *roomPresence) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	typing := make(chan conversation.Snapshot, 1)
	cards := make(chan conversation.Snapshot, 1)
	typingDone, cardsDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(typingDone)
		p.runTyping(ctx, typing)
	}()
	go func() {
		defer close(cardsDone)
		p.runStatusCard(ctx, cards)
	}()
	defer func() {
		cancel()
		<-typingDone
		<-cardsDone
		close(p.done)
	}()
	for ctx.Err() == nil {
		read, stop := context.WithTimeout(ctx, presenceTimeout)
		wake, _ := p.source.WatchEvents(read, p.worker.owner, p.current.link.ConversationID)
		snapshot, err := p.snapshot(read)
		stop()
		publishLatest(typing, snapshot)
		publishLatest(cards, snapshot)
		if errors.Is(err, conversation.ErrNotFound) {
			p.release(wake)
			return
		}
		if err == nil && conversation.Status(snapshot.Status).Terminal() {
			// The final snapshot is enough. The card writer still listens for
			// policy changes so Off can unpin the card after the room stops.
			p.release(wake)
			<-ctx.Done()
			return
		}
		timer := time.NewTimer(presencePollInterval)
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
		p.release(wake)
		if !wait(ctx, presenceReadInterval) {
			return
		}
	}
}

func (p *roomPresence) release(wake <-chan struct{}) {
	if wake != nil {
		p.source.ReleaseWaiter(p.current.link.ConversationID, wake)
	}
}

func (p *roomPresence) snapshot(ctx context.Context) (conversation.Snapshot, error) {
	current, err := p.source.Get(ctx, p.worker.owner, p.current.link.ConversationID)
	if err != nil {
		return conversation.Snapshot{}, err
	}
	if current.ID != p.current.link.ConversationID {
		return conversation.Snapshot{}, conversation.ErrNotFound
	}
	return current.Snapshot(), nil
}

func publishLatest(ch chan conversation.Snapshot, snapshot conversation.Snapshot) {
	select {
	case <-ch:
	default:
	}
	ch <- snapshot
}

var errPresenceOutputDelayed = errors.New("presence updates are paused while Telegram chat delivery is delayed")

func (p *roomPresence) checkWrite(ctx context.Context) error {
	if waiting := p.room.deliveryDelay.Load(); waiting != nil && waiting.linkedRoom == p.current {
		return errPresenceOutputDelayed
	}
	return ctx.Err()
}

func (p *roomPresence) write(ctx context.Context, send func(context.Context, chatMember) error) error {
	return p.pacedWrite(ctx, p.checkWrite, send)
}

// writeCleanup preserves explicit cleanup of a known card during a delivery delay.
func (p *roomPresence) writeCleanup(ctx context.Context, send func(context.Context, chatMember) error) error {
	return p.pacedWrite(ctx, context.Context.Err, send)
}

// Membership returned by the write guard also supplies the pin permission.
func (p *roomPresence) pacedWrite(ctx context.Context, check func(context.Context) error, send func(context.Context, chatMember) error) error {
	if err := check(ctx); err != nil {
		return err
	}
	w := p.worker
	err := p.room.pacer.Attempt(ctx, check, func(ctx context.Context) error {
		var member chatMember
		return w.botPacer.Attempt(ctx, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			var err error
			member, err = w.authorizeMember(ctx, p.current.link, p.current.generation)
			return err
		}, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			return send(ctx, member)
		})
	})
	return w.observeChatMigration(p.room.id, err)
}
