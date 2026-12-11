package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	albumQuietWindow  = 750 * time.Millisecond
	albumMaxWindow    = 2 * time.Second
	roomUpdateRetry   = time.Second
	roomUpdateBudget  = 30 * time.Second
	roomRateLimitWait = 5 * time.Minute
	roomUpdateTries   = 3
)

type roomUpdate struct {
	message *message
	action  func()
	settled func()
}

// Telegram supplies an ID but no item count or end marker. The ordered chat
// inbox owns one pending album and settles all its updates together.
type albumBuffer struct {
	messages []message
	settled  []func()
	deadline time.Time
	timer    *time.Timer
	recent   [roomInboxCapacity]string
	next     int
}

func (b *albumBuffer) collect(m message, settled func()) bool {
	if settled != nil {
		b.settled = append(b.settled, settled)
	}
	if slices.ContainsFunc(b.messages, func(existing message) bool { return existing.ID == m.ID }) {
		return false
	}
	now := time.Now()
	b.messages = append(b.messages, m)
	if b.timer == nil {
		b.deadline = now.Add(albumMaxWindow)
		b.timer = time.NewTimer(albumQuietWindow)
	} else {
		b.timer.Reset(min(albumQuietWindow, b.deadline.Sub(now)))
	}
	return len(b.messages) > conversation.MaxMessageAttachments
}

func (b *albumBuffer) flush(w *worker, r *room) {
	if b.timer == nil {
		return
	}
	b.timer.Stop()
	b.timer = nil
	items := b.messages
	settled := b.settled
	b.messages = nil
	b.settled = nil
	b.recent[b.next] = items[0].MediaGroup
	b.next = (b.next + 1) % len(b.recent)
	for i := range items {
		items[i] = r.claimQueuedMessage(items[i])
	}
	if w.processMessage(items[0], items[1:]...) {
		for _, done := range settled {
			done()
		}
	}
}

func (w *worker) readInbox(r *room) {
	var album albumBuffer
	defer func() {
		if album.timer != nil {
			album.timer.Stop()
		}
	}()
	for w.ctx.Err() == nil {
		var elapsed <-chan time.Time
		if album.timer != nil {
			elapsed = album.timer.C
		}
		select {
		case <-w.ctx.Done():
			return
		case <-elapsed:
			album.flush(w, r)
		case item := <-r.inbox:
			w.handleRoomUpdate(r, &album, item)
		}
	}
}

func (w *worker) handleRoomUpdate(r *room, album *albumBuffer, item roomUpdate) {
	m := item.message
	if m == nil || m.MediaGroup == "" {
		album.flush(w, r)
		if w.ctx.Err() != nil {
			return
		}
		if m != nil {
			if !w.processMessage(r.claimQueuedMessage(*m)) {
				return
			}
		} else {
			item.action()
		}
		w.settleRoomUpdate(item)
		return
	}
	if len(album.messages) != 0 && album.messages[0].MediaGroup != m.MediaGroup {
		album.flush(w, r)
	}
	if slices.Contains(album.recent[:], m.MediaGroup) {
		r.claimQueuedMessage(*m)
		w.settleRoomUpdate(item)
		return
	}
	if album.collect(*m, item.settled) {
		album.flush(w, r)
	}
}

func albumCommandMessage(first message, rest []message) message {
	if len(rest) == 0 {
		return first
	}
	var captions []string
	for _, item := range append([]message{first}, rest...) {
		first.Date = min(first.Date, item.Date)
		if item.ExternalReply != nil {
			first.ExternalReply = item.ExternalReply
		}
		if caption := strings.TrimSpace(item.Caption); caption != "" {
			captions = append(captions, caption)
		}
		if item.ReplyTo != nil {
			if first.ReplyTo != nil && first.ReplyTo.ID != item.ReplyTo.ID {
				first.ReplyTo = &repliedMessage{}
			} else {
				first.ReplyTo = item.ReplyTo
			}
		}
	}
	first.Caption = strings.Join(captions, "\n")
	return first
}

func (w *worker) processMessage(m message, albumItems ...message) bool {
	r := w.room(m.Chat.ID)
	input := roomInput{retryDeadline: time.Now().Add(roomUpdateBudget)}
	var lastErr error
	rateWaitLeft := roomRateLimitWait
	for attempt := 0; attempt < roomUpdateTries && w.ctx.Err() == nil; attempt++ {
		if err := w.pendingChatMigration(r.id); err != nil {
			lastErr = err
			break
		}
		if cooldown := time.Until(r.inputRetryAt); cooldown > 0 {
			if cooldown > rateWaitLeft {
				lastErr = delivery.RateLimited{RetryAfter: cooldown}
				break
			}
			if !wait(w.ctx, cooldown) {
				return false
			}
			// Provider cooldowns have their own total budget. They must not
			// renew the time available for reads, transfers or admission.
			rateWaitLeft -= cooldown
			input.retryDeadline = input.retryDeadline.Add(cooldown)
		}
		if !time.Now().Before(input.deadline()) {
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
			break
		}
		lastErr = w.handleMessage(m, &input, albumItems...)
		if lastErr == nil {
			return w.ctx.Err() == nil
		}
		if definitiveInputOutcome(lastErr) {
			break
		}
		if delay, limited := inputRetryAfter(lastErr); limited {
			r.inputRetryAt = time.Now().Add(delay)
			continue
		}
		delay := roomUpdateRetry
		if errors.Is(lastErr, conversation.ErrInboxFull) {
			delay = max(delay, 5*time.Second)
		}
		if attempt+1 == roomUpdateTries || delay >= time.Until(input.deadline()) {
			break
		}
		if input.request != nil && !input.retryNotified {
			noticeCtx, cancel := context.WithDeadline(w.ctx, input.deadline())
			title := w.inputTargetName(noticeCtx, input)
			notice := "Pandbox has not confirmed this message to " + title + " yet. A retry is in progress."
			if errors.Is(lastErr, conversation.ErrInboxFull) {
				notice = "The inbox of " + title + " is full. A retry is in progress."
			}
			input.retryNotified = true
			w.replyToInput(noticeCtx, r, m, input, notice)
			cancel()
		}
		if delay >= time.Until(input.deadline()) || !wait(w.ctx, delay) {
			break
		}
	}
	if w.ctx.Err() == nil && lastErr != nil && m.From != nil && m.From.ID == w.bound.Load() {
		w.reportRefusedInput(r, m, input, lastErr)
	}
	return w.ctx.Err() == nil
}

func definitiveInputOutcome(err error) bool {
	var moved chatMigrated
	return errors.As(err, &moved) || errors.Is(err, errAccessDenied) || errors.Is(err, errAccessUnreachable) ||
		errors.Is(err, delivery.ErrLinkChanged) || inputRefused(err) || errors.Is(err, errTooManyAttachments) ||
		errors.Is(err, errAttachmentSource) || errors.Is(err, session.ErrNotFound)
}

func inputRetryAfter(err error) (time.Duration, bool) {
	var membership membershipUnavailable
	if errors.As(err, &membership) {
		return max(roomUpdateRetry, membership.retryAfter), true
	}
	var rate delivery.RateLimited
	if errors.As(err, &rate) {
		return max(roomUpdateRetry, rate.RetryAfter), true
	}
	return 0, false
}

func (w *worker) reportRefusedInput(r *room, m message, input roomInput, err error) {
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	defer cancel()
	notice := "Pandbox could not send this message because the room is unavailable."
	notDelivered := func(reason string) string {
		notice := "Not delivered to " + w.inputTargetName(ctx, input) + ": " + reason
		if hint := input.transcript.notDeliveredHint(); hint != "" {
			notice += " " + hint
		}
		return notice
	}
	var moved chatMigrated
	_, rateLimited := inputRetryAfter(err)
	if rateLimited || errors.As(err, &moved) || errors.Is(err, errAccessUnknown) ||
		errors.Is(err, errAccessDenied) || errors.Is(err, errAccessUnreachable) || errors.Is(err, delivery.ErrLinkChanged) {
		input.generation = ""
	}
	switch {
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		notice = "Pandbox already got another version of this message. Check its delivery."
	case input.unconfirmed && (errors.Is(err, conversation.ErrStopped) || errors.Is(err, conversation.ErrNotFound)):
		notice = "Pandbox could not confirm this message’s outcome. The original room stopped."
	case input.unconfirmed:
		notice = "Pandbox could not confirm this message’s outcome. Check its delivery in Pandbox before resending."
	case errors.As(err, &moved):
		notice = "Pandbox could not send this message because the Telegram group moved. Check the new chat’s link in Pandbox before resending."
	case rateLimited:
		notice = "Pandbox could not send this message because Telegram is rate-limiting the chat. Try again after the cooldown."
		if input.preparingFiles {
			notice = "Telegram is rate-limiting the attachment download. Resend the attachment after the cooldown or upload it in Pandbox."
		}
	case errors.Is(err, errPrivacyNeedsAdmin):
		notice = "Make the Pandbox bot an administrator in this group, then resend your message. The bot has privacy mode enabled."
	case errors.Is(err, errAccessUnknown), errors.Is(err, errAccessDenied), errors.Is(err, errAccessUnreachable):
		notice = "Pandbox could not confirm your access to the chat. Check the chat before resending."
	case input.preparingFiles && (input.transcribing || errors.Is(err, errVoiceUnavailable)) && !errors.Is(err, delivery.ErrLinkChanged):
		notice = voicePreparationNotice(err)
		if reason := chatintegrations.InputRefusal(err); reason != "" {
			notice = notDelivered(reason + ".")
		}
	case (input.preparingFiles || errors.Is(err, errAttachmentSource)) && !errors.Is(err, delivery.ErrLinkChanged):
		notice = attachmentNotice(err)
	case errors.Is(err, conversation.ErrInboxFull):
		notice = notDelivered("the inbox is still full. Send the message again when there is room.")
	case errors.Is(err, conversation.ErrBacklog):
		notice = notDelivered("Pandbox is still waiting to save conversation events. Send the message again later.")
	case errors.Is(err, conversation.ErrRecovering):
		notice = notDelivered("Pandbox is still restoring the conversation. Send the message again later.")
	default:
		if reason := chatintegrations.InputRefusal(err); reason != "" {
			notice = notDelivered(reason + ".")
		}
	}
	w.replyToInput(ctx, r, m, input, notice)
}

func (w *worker) inputTargetName(ctx context.Context, input roomInput) string {
	if !input.route.role.Valid() {
		return "the agent"
	}
	read, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if current, err := w.service.deps.Conversations.Get(read, w.owner, input.link.ConversationID); err == nil &&
		current.ID == input.link.ConversationID {
		if participant := current.Participant(input.route.role); participant != nil {
			if name := agentKindName(participant.Spec); name != "" {
				return name
			}
		}
	}
	return "the " + chatintegrations.StatusRoleLabel(input.route.role) + " agent"
}

func (w *worker) replyToInput(parent context.Context, r *room, source message, input roomInput, text string) {
	w.replyToInputWithEntities(parent, r, source, input, formattedText{text: text})
}

func (w *worker) replyToInputWithEntities(parent context.Context, r *room, source message, input roomInput, reply formattedText) {
	text, entities := reply.text, reply.entities
	owner := w.bound.Load()
	if source.From == nil || source.From.ID != owner || source.From.IsBot || source.SenderChat != nil ||
		!supportedChat(source.Chat, owner) || source.Chat.ID != r.id || source.ID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, requestTimeout)
	defer cancel()
	if input.link != (Link{}) && input.generation != "" {
		err := w.send(ctx, r, sendMessage{
			ChatID: r.id, ThreadID: source.ThreadID, Text: text, Entities: entities, Reply: &replyParameters{MessageID: source.ID},
		}, func(ctx context.Context) error {
			if w.bound.Load() != owner {
				return errAccessDenied
			}
			return w.authorize(ctx, input.link, input.generation)
		})
		var migrated chatMigrated
		var refused apiRefusal
		sendRefused := errors.As(err, &refused) || errors.As(err, &migrated) || errors.Is(err, delivery.ErrLinkChanged) ||
			errors.Is(err, errAccessDenied) || errors.Is(err, errAccessUnknown) || errors.Is(err, errAccessUnreachable)
		if err == nil || !sendRefused {
			return // A lost acknowledgement cannot prove that the reply was not sent.
		}
	}
	label := "your Telegram chat"
	if source.Chat.group() {
		label = "your Telegram group"
		if title := strings.Join(strings.Fields(cardPlainText.Replace(source.Chat.Title)), " "); title != "" {
			label = "“" + splitText(title, 160)[0] + "”"
		}
	}
	prefix := "Message in " + label + ". "
	_ = w.send(ctx, w.room(owner), sendMessage{
		ChatID: owner, Text: prefix + text, Entities: appendShiftedEntities(nil, entities, textWidth(prefix)),
	}, func(ctx context.Context) error {
		return w.access(ctx, owner, owner)
	})
}

func (w *worker) settleRoomUpdate(item roomUpdate) {
	if item.settled != nil && w.ctx.Err() == nil {
		item.settled()
	}
}
