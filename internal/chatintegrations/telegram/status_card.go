package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	statusCardRetryDelay = 15 * time.Second
	pinPermissionRetry   = time.Minute
)

var errStatusCardRecapChanged = errors.New("the status card recap changed before dispatch")

type statusCard struct {
	presence        *roomPresence
	id              int64
	loaded          bool
	savePending     bool
	createUncertain bool
	retiring        bool
	pinned          bool
	unpinAttempted  bool
	modeCtx         context.Context
	lastText        string
	pinCheckAfter   time.Time
	checkMembership bool
}

func (p *roomPresence) runStatusCard(ctx context.Context, updates <-chan conversation.Snapshot) {
	card := statusCard{presence: p}
	defer p.worker.pinUnavailable.Delete(p.current)
	var snapshot conversation.Snapshot
	var retryAt time.Time
	var previousPolicy context.Context
	for ctx.Err() == nil {
		mode, policy := p.worker.currentStatusCardPolicy()
		if policy != previousPolicy {
			retryAt, previousPolicy = time.Time{}, policy
		}
		if !time.Now().Before(retryAt) {
			err := card.reconcile(ctx, policy, mode, snapshot)
			if errors.Is(err, delivery.ErrLinkChanged) {
				return
			}
			retryAt = statusCardRetryAt(err)
		}
		var timer *time.Timer
		var retry <-chan time.Time
		if !retryAt.IsZero() {
			timer = time.NewTimer(time.Until(retryAt))
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-policy.Done():
		case snapshot = <-updates:
		case <-retry:
		case <-p.pinChanges:
			card.checkMembership = true
			card.pinCheckAfter = time.Time{}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func statusCardRetryAt(err error) time.Time {
	if err == nil {
		return time.Time{}
	}
	delay := statusCardRetryDelay
	var rate delivery.RateLimited
	var membership membershipUnavailable
	switch {
	case errors.As(err, &rate):
		delay = max(delay, rate.RetryAfter)
	case errors.As(err, &membership):
		delay = max(delay, membership.retryAfter)
	}
	return time.Now().Add(delay)
}

func (c *statusCard) reconcile(ctx, policy context.Context, mode credentials.ChannelHeaderMode, snapshot conversation.Snapshot) error {
	p := c.presence
	link, generation := p.current.link, p.current.generation
	terminal := snapshot.ID == link.ConversationID && conversation.Status(snapshot.Status).Terminal()
	if terminal {
		p.worker.pinUnavailable.Delete(p.current)
	}
	store := p.worker.service.deps.Links
	if !c.loaded {
		read, cancel := context.WithTimeout(ctx, presenceTimeout)
		id, err := store.TelegramStatusMessage(read, link, generation)
		cancel()
		if err != nil {
			return err
		}
		c.id, c.loaded = id, true
	}
	if c.savePending {
		if err := c.save(ctx); err != nil {
			return err
		}
	}
	if c.retiring {
		if err := c.retire(ctx); err != nil {
			return err
		}
	}
	if c.modeCtx != policy {
		if c.modeCtx != nil {
			c.checkMembership = true
			c.pinCheckAfter = time.Time{}
		}
		c.modeCtx = policy
		c.unpinAttempted = false
	}
	write, cancel := context.WithCancel(policy)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()

	if mode == credentials.ChannelHeaderOff {
		p.worker.pinUnavailable.Delete(p.current)
		if c.id == 0 || c.unpinAttempted {
			return nil
		}
		// A mode change can cancel the ACK after Telegram unpins the card.
		c.pinned = false
		// Keep the exact card in history for re-enabling and worker replacement.
		err := p.bestEffortUnpin(write, c.id)
		if write.Err() == nil && err == nil {
			c.unpinAttempted = true
		}
		return err
	}
	if snapshot.ID != link.ConversationID || terminal && c.id == 0 {
		return nil
	}
	if c.checkMembership && !terminal {
		read, cancel := context.WithTimeout(write, presenceTimeout)
		member, err := p.worker.authorizeMember(read, link, generation)
		cancel()
		if err != nil {
			return err
		}
		c.notePinPermission(member)
		c.checkMembership = false
	}
	if !c.createUncertain {
		if err := c.render(write, mode, snapshot); err != nil {
			c.retiring = c.id != 0 && errors.Is(err, errMessageEditUnavailable)
			return err
		}
		if c.savePending {
			if err := c.save(ctx); err != nil {
				return err
			}
		}
	}
	if c.id != 0 && !terminal && !c.pinned {
		return c.pin(write)
	}
	return nil
}

func (c *statusCard) save(ctx context.Context) error {
	p := c.presence
	write, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	if err := p.worker.service.deps.Links.SaveTelegramStatusMessage(write, p.current.link, p.current.generation, c.id); err != nil {
		return err
	}
	c.savePending = false
	return nil
}

func (c *statusCard) retire(ctx context.Context) error {
	p := c.presence
	if !c.unpinAttempted {
		// A confirmed unavailable edit can mean that the old message still
		// exists but cannot be edited. Unpin only that message before clearing it.
		err := p.bestEffortUnpin(ctx, c.id)
		var rate delivery.RateLimited
		if errors.As(err, &rate) {
			return err
		}
		c.unpinAttempted = true
	}
	write, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	if err := p.worker.service.deps.Links.ClearTelegramStatusMessage(write, p.current.link, p.current.generation, c.id); err != nil {
		return err
	}
	c.id, c.lastText = 0, ""
	c.retiring, c.pinned, c.unpinAttempted = false, false, false
	return nil
}

type recapDispatch interface {
	Sandboxes
	BeginRecapHeader(context.Context, string, string, string) (context.Context, func(), error)
}

func (c *statusCard) render(ctx context.Context, mode credentials.ChannelHeaderMode, snapshot conversation.Snapshot) error {
	p, sessionID := c.presence, snapshot.SessionID
	w := p.worker
	var name, task, recap string
	sandboxes := w.service.deps.Sandboxes
	guard, canGuardRecap := sandboxes.(recapDispatch)
	if sandboxes != nil && sessionID != "" {
		read, cancel := context.WithTimeout(ctx, presenceTimeout)
		sandbox, err := sandboxes.Get(read, w.owner, sessionID)
		cancel()
		if err != nil {
			return err
		}
		name = chatintegrations.SandboxRoomName(sandbox)
		task = sandbox.TaskDescription
		if visible := sandbox.VisibleRecap(); visible != nil {
			recap = visible.Summary
		}
	}
	text := chatintegrations.FormatChatHeader(snapshot, name, mode)
	if mode == credentials.ChannelHeaderFull {
		prefix := task
		if prefix == "" {
			prefix = recap
		}
		text = chatintegrations.PrependChatSummary(text, cardPlainText.Replace(prefix), 1024)
	}
	if text == "" || text == c.lastText {
		return nil
	}
	write, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	return p.write(write, func(ctx context.Context, member chatMember) error {
		if !conversation.Status(snapshot.Status).Terminal() {
			c.notePinPermission(member)
		}
		if mode == credentials.ChannelHeaderFull && canGuardRecap && sessionID != "" {
			request, end, err := guard.BeginRecapHeader(ctx, w.owner, sessionID, recap)
			if err != nil {
				return err
			}
			if request == nil {
				return errStatusCardRecapChanged
			}
			defer end()
			ctx = request
		}
		if err := p.checkWrite(ctx); err != nil {
			return err
		}
		if c.id == 0 {
			sent, err := w.client.send(ctx, sendMessage{
				ChatID: p.room.id, Text: text, Preview: &linkPreview{Disabled: true},
			})
			if err != nil {
				var refusal apiRefusal
				var rate delivery.RateLimited
				c.createUncertain = !errors.As(err, &refusal) && !errors.As(err, &rate)
				return err
			}
			c.id, c.savePending, c.lastText = sent.ID, true, text
			return nil
		}
		if err := w.client.editCard(ctx, p.room.id, c.id, text); err != nil {
			// An unacknowledged edit might have changed the card.
			c.lastText = ""
			return err
		}
		c.lastText = text
		return nil
	})
}

func (c *statusCard) pin(ctx context.Context) error {
	p := c.presence
	if time.Now().Before(c.pinCheckAfter) {
		return nil
	}
	write, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	if !c.pinCheckAfter.IsZero() {
		// Recheck a known denial without consuming an output slot. The actual
		// pin still runs the full authorization after pacing.
		member, err := p.worker.authorizeMember(write, p.current.link, p.current.generation)
		if err != nil {
			return err
		}
		if !c.notePinPermission(member) {
			return nil
		}
	}
	return p.write(write, func(ctx context.Context, member chatMember) error {
		if !c.notePinPermission(member) {
			return nil
		}
		err := p.worker.client.pinStatusMessage(ctx, statusMessageAddress{p.room.id, c.id})
		c.pinned = err == nil
		return err
	})
}

func (c *statusCard) notePinPermission(member chatMember) bool {
	p := c.presence
	if canPinStatus(p.room.id, member) {
		p.worker.pinUnavailable.Delete(p.current)
		c.pinCheckAfter = time.Time{}
		return true
	}
	p.worker.pinUnavailable.Store(p.current, true)
	c.pinned = false
	c.pinCheckAfter = time.Now().Add(pinPermissionRetry)
	return false
}

func canPinStatus(chatID int64, member chatMember) bool {
	return chatID > 0 || member.Status == memberCreator ||
		member.Status == memberAdministrator && member.CanPinMessages
}

func (p *roomPresence) bestEffortUnpin(ctx context.Context, id int64) error {
	write, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	return p.writeCleanup(write, func(ctx context.Context, member chatMember) error {
		if canPinStatus(p.room.id, member) {
			err := p.worker.client.unpinStatusMessage(ctx, statusMessageAddress{p.room.id, id})
			var rate delivery.RateLimited
			if errors.As(err, &rate) {
				return err
			}
		}
		return nil
	})
}

func (w *worker) unpinClosedStatus(ctx context.Context, r *room, current linkedRoom) {
	read, cancel := context.WithTimeout(ctx, presenceTimeout)
	defer cancel()
	id, err := w.service.deps.Links.TelegramStatusMessage(read, current.link, current.generation)
	if err == nil && id > 0 {
		p := roomPresence{worker: w, room: r, current: current}
		_ = p.bestEffortUnpin(read, id)
	}
}
