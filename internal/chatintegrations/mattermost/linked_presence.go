package mattermost

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type linkedRoomPresence struct {
	generation string
	cancel     context.CancelFunc
	done       chan struct{}
	view       *roomPresence
}

// The caller holds room.mu. Presence has its own lifetime so a paused post
// delivery does not hide the current state of the conversation.
func (w *worker) resumePresence(r *room, checkpoints roomCheckpoints, generation string, created conversation.Snapshot) {
	source, ok := w.service.deps.Conversations.(delivery.LiveStateSource)
	if !ok {
		return
	}
	if current := r.presence; current != nil && current.generation == generation {
		select {
		case <-current.done:
		default:
			return
		}
	}
	r.stopPresence()
	ctx, cancel := context.WithCancel(w.ctx)
	presence := w.newRoomPresence(source, checkpoints, generation)
	if recovery := r.outputRecovery.Load(); recovery != nil && recovery.generation == generation {
		presence.recovery = recovery
	}
	presence.headerWritten = func(text string) {
		r.writtenHeader.Store(&writtenChannelHeader{link: checkpoints.link, generation: generation, text: text})
	}
	presence.ccWarnings = r.ccWarningsFor(generation)
	active := &linkedRoomPresence{generation: generation, cancel: cancel, done: make(chan struct{}), view: presence}
	if !w.launch(func() {
		defer close(active.done)
		presence.run(ctx, created)
	}) {
		cancel()
		return
	}
	r.presence = active
}

func (p *linkedRoomPresence) refresh() {
	if p != nil {
		select {
		case p.view.wake <- struct{}{}:
		default:
		}
	}
}

func (r *room) stopPresence() {
	if r.presence != nil {
		r.presence.cancel()
		<-r.presence.done
		r.presence = nil
	}
}

func (w *worker) roomPresenceWriter(authority *outputAuthority) *roomPresence {
	return &roomPresence{
		channelID: authority.checkpoints.link.ChannelID, botID: w.config.BotID,
		client: w.client, logger: w.service.deps.Logger, pacer: w.outputPacer, checkLink: authority.checkIdentity,
	}
}

func (w *worker) newRoomPresence(source delivery.LiveStateSource, checkpoints roomCheckpoints, generation string) *roomPresence {
	link := checkpoints.link
	authority := outputAuthority{worker: w, checkpoints: checkpoints, generation: generation,
		owner: w.boundUser()}
	authority.verifiedTo.Store(time.Now().Add(membershipRecheckPeriod).UnixNano())
	presence := w.roomPresenceWriter(&authority)
	presence.wake = make(chan struct{}, 1)
	presence.headerMode = func() channelHeaderPolicy { return w.channelHeader.current(w.ctx, w.config.ChannelHeaderMode) }
	presence.observe = func(ctx context.Context) (conversation.Snapshot, error) {
		if err := authority.checkOnce(ctx); err != nil {
			return conversation.Snapshot{}, err
		}
		room, err := source.Get(ctx, w.owner, link.ConversationID)
		if err != nil {
			return conversation.Snapshot{}, err
		}
		if room.ID != link.ConversationID {
			return conversation.Snapshot{}, errRoomAccessDenied
		}
		return room.Snapshot(), nil
	}
	presence.watchEvents = func(ctx context.Context) (<-chan struct{}, error) {
		return source.WatchEvents(ctx, w.owner, link.ConversationID)
	}
	presence.releaseWaiter = func(wake <-chan struct{}) { source.ReleaseWaiter(link.ConversationID, wake) }
	if w.service.deps.Sandboxes != nil {
		presence.readHeaderSandbox = w.sessionHeader
	}
	if guarded, ok := w.service.deps.Sandboxes.(interface {
		BeginRecapHeader(context.Context, string, string, string) (context.Context, func(), error)
	}); ok {
		presence.beginSummaryDispatch = func(ctx context.Context, id, summary string) (context.Context, func(), error) {
			return guarded.BeginRecapHeader(ctx, w.owner, id, summary)
		}
	}
	return presence
}

func (w *worker) sessionHeader(ctx context.Context, id string) (headerSandbox, error) {
	sandbox, err := w.service.deps.Sandboxes.Get(ctx, w.owner, id)
	if err != nil {
		return headerSandbox{}, err
	}
	result := headerSandbox{taskDescription: sandbox.TaskDescription}
	if sandbox.DisplayIdentity != nil {
		result.name = sandbox.DisplayIdentity.Name
	}
	if summary := sandbox.VisibleRecap(); summary != nil {
		result.recap = summary.Summary
	}
	return result, nil
}
