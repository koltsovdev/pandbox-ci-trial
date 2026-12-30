package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

var (
	errAccessDenied      = errors.New("access to the Telegram chat was denied")
	errAccessUnknown     = errors.New("could not confirm access to the Telegram chat")
	errAccessUnreachable = fmt.Errorf("%w: Telegram rejected the membership lookup", errAccessUnknown)
	errPrivacyNeedsAdmin = fmt.Errorf("%w: Telegram bot privacy mode requires group administrator rights", errAccessDenied)
)

const textLimit = 4096

// Keep the membership retry delay separate from write rate limits. A rate
// limit on membership must not retry a partially delivered event's next part.
type membershipUnavailable struct{ retryAfter time.Duration }

func (e membershipUnavailable) Error() string { return errAccessUnknown.Error() }
func (e membershipUnavailable) Unwrap() error { return errAccessUnknown }

type linkCheckpoints struct {
	store Links
	link  Link
}

func (c linkCheckpoints) LoadCheckpoint(ctx context.Context) (delivery.Checkpoint, error) {
	return c.store.TelegramCheckpoint(ctx, c.link)
}

func (c linkCheckpoints) CompareAndAdvance(ctx context.Context, previous delivery.Checkpoint, seq uint64) (bool, error) {
	return c.store.AdvanceTelegramCheckpoint(ctx, c.link, previous, seq)
}

type roomReader = delivery.ActiveReader[deliveryMarks]

func (w *worker) access(ctx context.Context, chatID int64, owner int64) error {
	_, err := w.accessMember(ctx, chatID, owner)
	return err
}

func (w *worker) accessMember(ctx context.Context, chatID int64, owner int64) (chatMember, error) {
	if owner <= 0 || owner != w.bound.Load() ||
		(w.ctx.Err() != nil && !delivery.FinishingAcceptedOutput(ctx, w.ctx)) {
		return chatMember{}, errAccessDenied
	}
	if chatID == owner {
		return chatMember{}, nil
	}
	if chatID >= 0 {
		return chatMember{}, errAccessDenied
	}
	if err := w.pendingChatMigration(chatID); err != nil {
		return chatMember{}, err
	}
	bot, err := w.client.member(ctx, chatID, w.config.BotID)
	if err != nil {
		return chatMember{}, accessError(w.observeChatMigration(chatID, err))
	}
	if !bot.member() || bot.Status == memberRestricted && !bot.CanSendMessages {
		return chatMember{}, errAccessDenied
	}
	if !w.config.PrivacyOff && !bot.administrator() {
		if bot.Status == memberRegular {
			return chatMember{}, errPrivacyNeedsAdmin
		}
		return chatMember{}, errAccessDenied
	}
	member, err := w.client.member(ctx, chatID, owner)
	if err == nil {
		if member.member() {
			return bot, nil
		}
		return chatMember{}, errAccessDenied
	}
	var migrated chatMigrated
	if bot.administrator() || errors.As(err, &migrated) {
		return chatMember{}, accessError(w.observeChatMigration(chatID, err))
	}
	// Telegram only guarantees getChatMember for other users when the bot
	// is an administrator. The admin list can also positively prove access.
	var rate delivery.RateLimited
	if errors.As(err, &rate) {
		return chatMember{}, accessError(err)
	}
	admins, listErr := w.client.administrators(ctx, chatID)
	if listErr == nil {
		for _, admin := range admins {
			if admin.User.ID == owner && admin.administrator() {
				return bot, nil
			}
		}
		return chatMember{}, errAccessUnknown
	}
	var refusal apiRefusal
	if errors.As(listErr, &refusal) {
		// The fallback may itself require access the non-admin bot lacks.
		return chatMember{}, errAccessUnknown
	}
	return chatMember{}, accessError(w.observeChatMigration(chatID, listErr))
}

func accessError(err error) error {
	var migrated chatMigrated
	if errors.As(err, &migrated) {
		return err
	}
	var refusal apiRefusal
	if errors.As(err, &refusal) {
		switch refusal.code {
		case http.StatusBadRequest:
			return errAccessUnreachable
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return errAccessDenied
		}
	}
	var rate delivery.RateLimited
	if errors.As(err, &rate) {
		return membershipUnavailable{retryAfter: rate.RetryAfter}
	}
	return errAccessUnknown
}

// authorize fences each outgoing write even if it waited for pacing. The
// reader never acquires the room lock, so room operations can stop and join it.
func (w *worker) authorize(ctx context.Context, link Link, generation string) error {
	_, err := w.authorizeMember(ctx, link, generation)
	return err
}

func (w *worker) authorizeMember(ctx context.Context, link Link, generation string) (chatMember, error) {
	bot, err := w.accessMember(ctx, link.ChatID, w.bound.Load())
	if err != nil {
		return chatMember{}, err
	}
	cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil {
		return chatMember{}, err
	}
	if cp.Generation != generation {
		return chatMember{}, delivery.ErrLinkChanged
	}
	return bot, nil
}

// followOutput is called under the room lock.
func (w *worker) followOutput(ctx context.Context, r *room, link Link) error {
	if err := w.access(ctx, link.ChatID, w.bound.Load()); err != nil {
		w.holdForAccess(ctx, r, link, err)
		return err
	}
	base := linkCheckpoints{store: w.service.deps.Links, link: link}
	switch r.closing.state {
	case terminal.CloseKept, terminal.CloseDeleted, terminal.CloseClosed:
		if r.closing.target.link == link {
			cp, err := base.LoadCheckpoint(ctx)
			if err != nil {
				return err
			}
			if cp.Generation == r.closing.target.generation {
				return delivery.ErrLinkChanged
			}
		}
	}
	replay := delivery.Reader{OwnerID: w.owner, ConversationID: link.ConversationID,
		Source: w.service.deps.Conversations, Checkpoints: base}
	freshGeneration := r.freshGeneration
	var wasSeeded bool
	err := r.output.Resume(ctx, delivery.RoomResume[deliveryMarks]{
		Parent: w.ctx, Replay: replay, Launch: w.launch,
		OnCheckpoint: func(cp delivery.Checkpoint) {
			wasSeeded = cp.Seeded
			target := linkedRoom{link, cp.Generation}
			waiting := r.deliveryDelay.Load()
			if waiting != nil && waiting.linkedRoom != target {
				r.deliveryDelay.CompareAndSwap(waiting, nil)
				w.service.accessEpisodes.Delete(waiting.linkedRoom)
				waiting = nil
			}
			if waiting == nil {
				w.noteOutputAccess(ctx, target, false)
			}
		},
		Run: func(reader *roomReader, checkpoint delivery.Checkpoint) error {
			target := linkedRoom{link, checkpoint.Generation}
			follower := replay
			follower.Checkpoints = outputCheckpoints{linkCheckpoints: base, room: r, target: target,
				recovered: func(ctx context.Context) { w.noteOutputAccess(ctx, target, false) },
			}
			sink := &outputSink{worker: w, room: r, link: link, generation: checkpoint.Generation, marks: &reader.Data}
			history := sink.activity()
			if !history.restartRead && wasSeeded && freshGeneration != checkpoint.Generation {
				follower.Source = retainedHeadSource{Source: follower.Source, history: history}
			} else {
				history.restartRead = true
			}
			follower.Sink = sink
			follower.OnDeferred = func(blocked *delivery.Blocked) { w.recordOutputDelay(r, target, blocked) }
			return w.retryOutput(reader.Context, r, target, follower, checkpoint)
		},
	})
	if errors.Is(err, delivery.ErrReaderStopped) {
		return errAccessDenied
	}
	return err
}

type outputSink struct {
	worker             *worker
	room               *room
	link               Link
	generation         string
	refusalAfterPrefix bool
	marks              *deliveryMarks
	plans              map[conversation.Role]planPost
	fileRefusal        fileRefusal
	deferredFileSeq    uint64
	eventSeq           uint64
}

type plainPublication struct {
	seq     uint64
	kind    string
	request sendMessage
	part    textPart
}

// Telegram cannot tell a cold reader whether a create preceded a missing
// cursor CAS. The first successful source read bounds that ambiguity to its
// retained head. An empty read at the cursor makes later live output normal.
type retainedHeadSource struct {
	delivery.Source
	history *activityHistory
}

func (s retainedHeadSource) Events(ctx context.Context, owner, conversationID string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	events, wake, current, err := s.Source.Events(ctx, owner, conversationID, after, limit)
	if err == nil && !s.history.restartRead {
		s.history.restartRead = true
		if len(events) != 0 || current.Snapshot().EventSeq > after {
			s.history.restartHead = after + 1
		}
	}
	return events, wake, current, err
}

func (s retainedHeadSource) WatchEvents(ctx context.Context, owner, conversationID string) (<-chan struct{}, error) {
	if source, ok := s.Source.(delivery.LiveStateSource); ok {
		return source.WatchEvents(ctx, owner, conversationID)
	}
	return nil, nil
}

func (s *outputSink) isRetainedHead(seq uint64) bool {
	return seq != 0 && s.activity().restartHead == seq
}

func (s *outputSink) SendEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	event, pending := chatintegrations.ResolveSandboxDeletionEvent(ctx, current, event, func(ctx context.Context, id string) (conversation.Conversation, error) {
		return s.worker.service.deps.Conversations.Get(ctx, s.worker.owner, id)
	})
	if pending {
		return delivery.Result{Outcome: delivery.PendingOutcome}
	}
	if s.eventSeq != event.Seq {
		s.refusalAfterPrefix = false
	}
	s.eventSeq = event.Seq
	history := s.activity()
	if event.Seq != 0 && history.lastSkipped == event.Seq {
		return delivery.Result{Outcome: delivery.Skipped}
	}
	if event.Seq != 0 && history.lastConfirmed == event.Seq {
		return delivery.Result{Outcome: delivery.Delivered}
	}
	if event.Type == conversation.EventMessageDelivered {
		if _, posted := s.partnerPostForOutcome(event); !posted {
			s.marks.settle(eventString(event, "message_id"))
			return delivery.Result{Outcome: delivery.Ignored}
		}
	}
	visible, _, err := history.messageFilter.ForEvent(ctx, event, s.worker.outputPresentation().DisabledMessageSources,
		func(ctx context.Context, id string) (conversation.Message, error) {
			if entry, ok := s.partnerPostForOutcome(event); ok {
				return conversation.Message{From: entry.recipient.Other(), To: entry.recipient}, nil
			}
			return s.worker.service.deps.Conversations.Message(ctx, s.worker.owner, current.ID, id)
		})
	if err != nil {
		return delivery.Result{Outcome: delivery.Deferred, Err: err}
	}
	orphans := s.closeOrphanTools(ctx, event)
	if orphans.Outcome != delivery.Ignored && orphans.Outcome != delivery.Delivered {
		return orphans
	}
	switch event.Type {
	case conversation.EventAgentStatus, conversation.EventAgentCompact:
		// These notices apply their own boundaries after confirmed delivery.
	default:
		history.placement.ApplyBoundary(event.AnchorEvent())
	}
	var result delivery.Result
	if visible {
		result = s.sendEvent(ctx, current, event)
	} else {
		result = s.finishFilteredEvent(ctx, current, event)
	}
	if orphans.Outcome == delivery.Delivered {
		if result.Outcome == delivery.Ignored || result.Outcome == delivery.Skipped {
			result = orphans
		} else if result.Outcome != delivery.Delivered {
			result.PartiallyDelivered = true
			s.refusalAfterPrefix = result.Permanent
		}
	}
	if result.Outcome == delivery.Delivered {
		history.lastConfirmed = event.Seq
	}
	if result.Outcome == delivery.Skipped {
		history.lastSkipped = event.Seq
	}
	return result
}

func (s *outputSink) sendEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	switch event.Type {
	case conversation.EventConversationStatus:
		if notice := chatintegrations.SandboxDeletionNotice(event); notice != "" {
			return s.writePlain(ctx, event.Seq, "sandbox_deletion", sendMessage{Text: notice}, false)
		}
	case conversation.EventMessage:
		return s.sendPartnerMessage(ctx, current, event)
	case conversation.EventSandboxMessage:
		return s.sendSandboxMessage(ctx, event)
	case conversation.EventUserInput:
		return s.sendWebInput(ctx, event)
	case conversation.EventMessageRefused:
		return s.sendMessageRefusal(ctx, current, event)
	case conversation.EventAgentStatus:
		return s.sendAgentStatus(ctx, current, event)
	case conversation.EventAgentText:
		return s.sendAgentText(ctx, current, event)
	case conversation.EventUserQuestion:
		return s.sendAgentText(ctx, current, chatintegrations.QuestionText(event))
	case conversation.EventOperationState:
		if eventString(event, "kind") == conversation.OperationCancel && eventString(event, "message_id") == "" && event.Role.Valid() {
			agent := agentKindName(chatintegrations.AnswerAgentSpec(current, event))
			if text := chatintegrations.CancelOutcome(eventString(event, "state"), agent); text != "" {
				return s.writePlain(ctx, event.Seq, "operation", sendMessage{Text: text}, false)
			}
		}
	case conversation.EventAgentFileExport:
		result := s.sendFileExport(ctx, current, event)
		if result.Outcome == delivery.Deferred {
			s.deferredFileSeq = event.Seq
		}
		if result.Permanent {
			s.fileRefusal = fileRefusal{seq: event.Seq, text: fileRefusalText(result.Err)}
		}
		return result
	case conversation.EventAgentTool:
		return s.sendToolActivity(ctx, current, event)
	case conversation.EventAgentTodo:
		return s.sendPlan(ctx, current, event)
	case conversation.EventAgentTurn:
		s.observePlanTurn(current.ID, event)
		if eventString(event, "phase") == "completed" {
			if eventString(event, "reason") == conversation.ReasonSandboxClosed {
				return s.finishFilteredTurn(ctx, event)
			}
			return s.finishActivityTurn(ctx, current, event)
		}
	case conversation.EventAgentCompact:
		return s.sendCompact(ctx, current, event)
	case conversation.EventAgentReasoning:
		return s.sendThinking(ctx, current, event)
	case conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown:
		s.marks.settle(eventString(event, "message_id"))
		editOnly := eventString(event, "reason") == conversation.ReasonSandboxClosed
		result := s.updatePartnerPost(ctx, event, editOnly)
		if result.Outcome != delivery.Ignored {
			return result
		}
		return s.sendDeliveryOutcome(ctx, current, event)
	}
	return delivery.Result{Outcome: delivery.Ignored}
}

func (s *outputSink) SendGap(ctx context.Context, _ conversation.Conversation, gap delivery.Gap) delivery.Result {
	history := s.activity()
	history.placement.ClearAnchors()
	if history.restartHead == gap.From {
		history.restartHead = gap.Through
	}
	text := fmt.Sprintf("Pandbox's retained history no longer includes conversation event %d.", gap.From)
	if gap.From != gap.Through {
		text = fmt.Sprintf("Pandbox's retained history no longer includes conversation events %d–%d.", gap.From, gap.Through)
	}
	result := s.writePlain(ctx, gap.Through, "gap", sendMessage{Text: text}, false)
	if result.Outcome == delivery.Delivered || result.Outcome == delivery.Skipped {
		s.observePlanGap()
	}
	return result
}

func (s *outputSink) SendRefusalNotice(ctx context.Context, _ conversation.Conversation, seq uint64) delivery.Result {
	history := s.activity()
	history.placement.BreakThinking()
	if s.fileRefusal.seq == seq && s.fileRefusal.text != "" {
		return s.writePlain(ctx, seq, "refusal", sendMessage{Text: s.fileRefusal.text}, false)
	}
	request := sendMessage{Text: fmt.Sprintf("Pandbox could not deliver conversation event %d in full.", seq)}
	result := s.writePlain(ctx, seq, "refusal", request, s.refusalAfterPrefix)
	if (result.Outcome == delivery.Delivered || result.Outcome == delivery.Skipped) && history.feed != nil && history.feed.seq == seq {
		history.feed = nil
	}
	return result
}

func (s *outputSink) writePlain(ctx context.Context, seq uint64, kind string, request sendMessage, visiblePrefix bool) delivery.Result {
	send := func(marked bool) delivery.Result {
		request.ChatID = s.room.id
		return s.writeRPC(ctx, visiblePrefix, marked, func(ctx context.Context) error {
			_, err := s.worker.client.send(ctx, request)
			return err
		})
	}
	if seq == 0 {
		return send(false)
	}
	history := s.activity()
	pending := &history.plain
	if kind == "refusal" {
		pending = &history.refusal
	}
	if pending.seq != seq || pending.kind != kind {
		*pending = plainPublication{seq: seq, kind: kind, request: request}
	}
	if pending.part.terminal() {
		return pending.part.result
	}
	request = pending.request
	marked := pending.part.state == textPartUncertain || s.isRetainedHead(seq)
	if marked {
		request.Text = possibleDuplicatePrefix + fitText(request.Text, deliveryTextLimit)
	}
	result := send(marked)
	result.Permanent = result.Permanent || agentTextPayloadRefused(result.Err)
	return pending.part.observe(s.finishMarkedCreate(seq, marked, result), true)
}

func (s *outputSink) write(ctx context.Context, text string, visiblePrefix bool) delivery.Result {
	return s.writeRPC(ctx, visiblePrefix, false, func(ctx context.Context) error {
		_, err := s.worker.client.send(ctx, sendMessage{ChatID: s.room.id, Text: text})
		return err
	})
}

func (s *outputSink) writeRPC(ctx context.Context, visiblePrefix, marked bool, send func(context.Context) error) delivery.Result {
	if marked {
		prepare, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		err := s.room.pacer.Attempt(prepare, func(context.Context) error { return nil }, func(preparation context.Context) error {
			return s.worker.botPacer.Attempt(preparation, func(ctx context.Context) error {
				return s.worker.authorize(ctx, s.link, s.generation)
			}, func(context.Context) error { return send(ctx) })
		})
		return writeResult(s.worker.observeChatMigration(s.room.id, err))
	}
	err := s.worker.write(ctx, s.room, func(ctx context.Context) error {
		for {
			err := s.worker.authorize(ctx, s.link, s.generation)
			if visiblePrefix || !errors.Is(err, errAccessUnknown) {
				return err
			}
			var unavailable membershipUnavailable
			_ = errors.As(err, &unavailable)
			if !wait(ctx, max(time.Second, unavailable.retryAfter)) {
				return ctx.Err()
			}
		}
	}, send)
	return writeResult(err)
}

var errMessagePayloadRefused = errors.New("message content was refused by Telegram")

func ordinaryTextRefused(method, description string) bool {
	if method != "sendMessage" && method != "editMessageText" {
		return false
	}
	switch description {
	case "Bad Request: message is too long", "Bad Request: message text is empty", "Bad Request: message must be non-empty":
		return true
	default:
		return strings.HasPrefix(description, "Bad Request: can't parse entities: ")
	}
}

func writeResult(err error) delivery.Result {
	if err == nil {
		return delivery.Result{Outcome: delivery.Delivered}
	}
	if errors.Is(err, errUnconfirmed) {
		return delivery.Result{Outcome: delivery.Unconfirmed, Err: err}
	}
	var refusal apiRefusal
	if !errors.Is(err, errRichUnsupported) && errors.As(err, &refusal) && accessError(err) == errAccessDenied {
		err = errAccessDenied
	}
	return delivery.Result{Outcome: delivery.Refused, Err: err, Permanent: errors.Is(err, errMessagePayloadRefused)}
}

func roleName(role conversation.Role) string {
	if role == conversation.Peer {
		return "Peer"
	}
	return "Primary"
}

func agentKindName(spec conversation.AgentSpec) string {
	if agent, ok := agents.Lookup(spec.Kind); ok {
		return agent.Label
	}
	return "Agent"
}

func agentName(spec conversation.AgentSpec) string {
	agent, known := agents.Lookup(spec.Kind)
	if !known {
		return "Agent"
	}
	if model, ok := agent.Model(spec.Model); ok {
		return agent.Label + " · " + model.Label
	}
	return agent.Label
}

// Count supplementary characters conservatively as two units and split only
// at rune boundaries. Plain-text sendMessage uses no entity parser.
func textWidth(text string) int {
	var width int
	for _, r := range text {
		width++
		if r > 0xffff {
			width++
		}
	}
	return width
}

func splitText(text string, limit int) []string {
	var parts []string
	var start, width int
	for index, r := range text {
		size := 1
		if r > 0xffff {
			size++
		}
		if width+size > limit {
			parts = append(parts, text[start:index])
			start, width = index, 0
		}
		width += size
	}
	if start < len(text) {
		parts = append(parts, text[start:])
	}
	return parts
}
