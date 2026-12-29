package mattermost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// One sender belongs to one reader. Its tool cards live for that reader only.
type eventSender struct {
	worker        *worker
	channelID     string
	postLimit     int
	toolPosts     map[toolCardKey]*toolCardPost
	toolStreams   map[conversation.Role]toolConnectionMark
	compacts      chatintegrations.CompactNotices
	toolClockCtx  context.Context
	toolClocks    sync.WaitGroup
	busy          atomic.Bool
	recovery      *outputRecovery
	placement     anchorplacement.Placement[conversation.Role, string]
	waits         map[conversation.Role]agentStartWait
	partnerPosts  *partnerPostBindings
	routes        *threadRoutes
	plans         map[conversation.Role]planPost
	pacer         *delivery.Pacer
	checkLink     func(context.Context) error
	generation    string
	filesDisabled bool
	fileRefusal   fileRefusal
	checkFileRoom func(context.Context) error
	checkFileLink func(context.Context) error
}

var errOutputSenderUnconfigured = errors.New("output sender lacks Mattermost pacing or authorization")

type eventOutputMode uint8

const (
	outputWithNotices eventOutputMode = iota
	outputWithoutNotices
	outputFiltered
)

type eventOutput struct {
	mode    eventOutputMode
	publish func() eventResult
}

func (s *eventSender) SendEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	event, pending := s.resolveSandboxDeletionEvent(ctx, current, event)
	if pending {
		return delivery.Result{Outcome: delivery.PendingOutcome}
	}
	return s.sendOutput(ctx, current, event, eventOutput{outputWithNotices, func() eventResult {
		return s.send(ctx, current, event)
	}})
}

func (s *eventSender) resolveSandboxDeletionEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) (resolved conversation.Event, pending bool) {
	return chatintegrations.ResolveSandboxDeletionEvent(ctx, current, event, func(ctx context.Context, id string) (conversation.Conversation, error) {
		return s.worker.service.deps.Conversations.Get(ctx, s.worker.owner, id)
	})
}

func (s *eventSender) sendOutput(ctx context.Context, current conversation.Conversation, event conversation.Event, output eventOutput) delivery.Result {
	s.busy.Store(true)
	defer s.busy.Store(false)
	if event.Type == conversation.EventAgentStatus {
		s.placement.Observe(event.AnchorEvent())
	} else {
		s.placement.ApplyBoundary(event.AnchorEvent())
	}
	s.observeToolClocks(current)
	if event.Type == conversation.EventAgentFileExport {
		return s.sendFileExport(ctx, current, event)
	}
	result := s.closeOrphanTools(ctx, event, output.mode)
	if result.settled() {
		result = append(result, output.publish()...)
	}
	return output.mode.result(result)
}

func (mode eventOutputMode) result(parts eventResult) delivery.Result {
	if parts.outcome() == deliveryIgnored {
		switch {
		case mode != outputFiltered:
			return delivery.Result{Outcome: delivery.Ignored}
		case slices.ContainsFunc(parts, confirmedPart):
			return delivery.Result{Outcome: delivery.Delivered}
		default:
			return delivery.Result{Outcome: delivery.Skipped}
		}
	}
	outcome := outputResult(parts[len(parts)-1])
	if !parts.settled() {
		outcome.PartiallyDelivered = slices.ContainsFunc(parts[:len(parts)-1], confirmedPart)
	}
	return outcome
}

func confirmedPart(part partResult) bool { return part.outcome == deliveryConfirmed }

func (s *eventSender) SendGap(ctx context.Context, current conversation.Conversation, gap delivery.Gap) delivery.Result {
	s.busy.Store(true)
	defer s.busy.Store(false)
	s.placement.ClearAnchors()
	text := fmt.Sprintf("Pandbox’s retained history no longer includes conversation events %d–%d.", gap.From, gap.Through)
	if gap.From == gap.Through {
		text = fmt.Sprintf("Pandbox’s retained history no longer includes conversation event %d.", gap.From)
	}
	result := s.sendDeliveryNotice(ctx, current.SessionID, text)
	if result.Outcome == delivery.Delivered || result.Outcome == delivery.Skipped {
		for role, state := range s.plans {
			state.afterGap = true
			s.plans[role] = state
		}
	}
	return result
}

func (s *eventSender) SendRefusalNotice(ctx context.Context, current conversation.Conversation, seq uint64) delivery.Result {
	s.busy.Store(true)
	defer s.busy.Store(false)
	s.placement.BreakThinking()
	if s.fileRefusal.sequence == seq && s.fileRefusal.message != "" {
		text := s.fileRefusal.message
		s.fileRefusal = fileRefusal{}
		return s.sendFileNotice(ctx, text)
	}
	return s.sendDeliveryNotice(ctx, current.SessionID, fmt.Sprintf("Pandbox could not deliver conversation event %d in full.", seq))
}

func (s *eventSender) NotifyDeferred(ctx context.Context, seq uint64, reason error) {
	if ctx.Err() != nil {
		return
	}
	if errors.Is(reason, errDeliveryNoticeLookup) || errors.Is(reason, chatintegrations.ErrMessageFilterLookup) {
		s.worker.service.deps.Logger.Warn("Mattermost is waiting to read a delivery outcome", "event_seq", seq, "error", reason)
		return
	}
	s.worker.service.deps.Logger.Warn("Mattermost is waiting to deliver a workspace file", "event_seq", seq, "reason", reason)
	ctx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	notice := s.sendFileNotice(ctx, "Pandbox is waiting to deliver a workspace file. You can still send messages. Later replies will follow this file.")
	if notice.Outcome != delivery.Delivered && ctx.Err() == nil {
		s.worker.service.deps.Logger.Warn("Mattermost file waiting notice was not confirmed", "event_seq", seq)
	}
}

func (s *eventSender) sendFileNotice(ctx context.Context, message string) delivery.Result {
	notice := s.createFilePost(ctx, post{Message: message})
	if notice.outcome == deliveryConfirmed && (notice.post.ID == "" || notice.post.ChannelID != s.channelID) {
		return delivery.Result{Outcome: delivery.Unconfirmed, Err: errResponse}
	}
	return outputResult(notice)
}

func (s *eventSender) sendDeliveryNotice(ctx context.Context, sandboxID, message string) delivery.Result {
	w := s.worker
	name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, sandboxID)
	text := fmt.Sprintf("%s Open Pandbox to check %s.\n%s", message, name, w.config.PublicURL)
	result := s.create(ctx, post{Message: text})
	if result.outcome == deliveryConfirmed && strings.TrimSpace(result.post.ID) == "" {
		return delivery.Result{Outcome: delivery.Unconfirmed, Err: errResponse}
	}
	// A failed notice cannot authorize skipping the event it describes.
	result.permanent = false
	return outputResult(result)
}

func outputResult(part partResult) delivery.Result {
	switch part.outcome {
	case deliveryConfirmed:
		return delivery.Result{Outcome: delivery.Delivered}
	case deliveryIgnored:
		return delivery.Result{Outcome: delivery.Ignored}
	case deliverySkipped:
		return delivery.Result{Outcome: delivery.Skipped}
	case deliveryRefused:
		return delivery.Result{Outcome: delivery.Refused, Err: part.err, Permanent: part.permanent}
	case deliveryDeferred:
		return delivery.Result{Outcome: delivery.Deferred, Err: part.err}
	default:
		return delivery.Result{Outcome: delivery.Unconfirmed, Err: part.err}
	}
}

func (s *eventSender) write(ctx context.Context, send func(context.Context) error) error {
	if s.pacer == nil || s.checkLink == nil {
		return errOutputSenderUnconfigured
	}
	if isMarkedPost(ctx) {
		request, cancel := context.WithTimeout(ctx, restRequestTimeout)
		defer cancel()
		return s.pacer.Attempt(request, s.checkLink, send)
	}
	return s.pacer.Write(ctx, s.checkLink, send)
}

func (s *eventSender) send(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	switch event.Type {
	case conversation.EventConversationStatus:
		return s.postConversationStatus(ctx, current, event)
	case conversation.EventOperationState:
		return s.postCancelOutcome(ctx, current, event)
	case conversation.EventAgentStatus:
		return s.postAgentStatus(ctx, current, event)
	case conversation.EventAgentStream:
		s.updateToolConnection(event)
	case conversation.EventAgentText:
		return s.postAgentText(ctx, current, event)
	case conversation.EventUserQuestion:
		return s.postAgentText(ctx, current, chatintegrations.QuestionText(event))
	case conversation.EventAgentReasoning:
		return s.postReasoning(ctx, current, event)
	case conversation.EventAgentTool:
		return s.postTool(ctx, current, event)
	case conversation.EventAgentTodo:
		return s.postPlan(ctx, current, event)
	case conversation.EventAgentTurn:
		s.observePlanTurn(current.ID, event)
		return s.postTurn(ctx, current, event)
	case conversation.EventAgentCompact:
		return s.postCompact(ctx, current, event)
	case conversation.EventMessage:
		return s.postPartnerMessage(ctx, current, event)
	case conversation.EventMessageRefused:
		return s.postMessageRefused(ctx, current, event)
	case conversation.EventSandboxMessage:
		return s.postSandboxMessage(ctx, event)
	case conversation.EventUserInput:
		return s.postWebInput(ctx, event)
	case conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown:
		return s.postDeliveryOutcome(ctx, current, event)
	}
	return nil
}

func (s *eventSender) create(ctx context.Context, p post) partResult {
	return s.createPost(ctx, p, s.write, false)
}

func (s *eventSender) createFilePost(ctx context.Context, p post) partResult {
	return s.createPost(ctx, p, s.writeFile, true)
}

func (s *eventSender) createPost(ctx context.Context, p post, write func(context.Context, func(context.Context) error) error, requireID bool) partResult {
	if scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope); ok {
		p.ChannelID = s.channelID
		receipt, key := scope.receipt("create/" + scope.key.part)
		result := receipt.create(ctx, s.worker.client, p, key, scope.writes.recovering, s.checkLink, write)
		if result.outcome == deliverySkipped && result.err != nil {
			operation, reason, status := providerFailure(result.err)
			s.worker.service.deps.Logger.Warn("Mattermost delivery recovery settled without confirmation",
				"channel", s.channelID, "event_seq", key.seq, "operation", operation, "reason_code", reason, "http_status", status)
		}
		return s.confirmPostAuthor(ctx, receipt.pending, result, receipt, write)
	}
	p.ChannelID, p.PendingPostID = s.channelID, rand.Text()
	result := deliverPart(ctx, write, func(ctx context.Context) (post, error) {
		saved, err := s.worker.client.createPost(ctx, p)
		if err == nil && requireID && strings.TrimSpace(saved.ID) == "" {
			return post{}, errResponse
		}
		return saved, err
	})
	result.permanent = result.outcome == deliveryRefused && errors.Is(result.err, statusError(http.StatusRequestEntityTooLarge))
	return s.confirmPostAuthor(ctx, p, result, nil, write)
}

type answerThread struct {
	root      string
	written   bool
	reserve   int
	codeQuote bool
	// The first part of a new thread can use different text and props.
	rootIdentity answerIdentity
	confirmed    func(post)
}

func (s *eventSender) postAgentText(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	text := eventText(event, "text")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	identity := s.textAuthor(ctx, current, event)
	if event.Role == conversation.Peer {
		return s.postInThread(ctx, current, event, s.placement.ReplyAnchor(event.Role), true, func(root string) eventResult {
			return s.postAnswer(ctx, identity, text, &answerThread{root: root})
		})
	}
	return s.postAnswer(ctx, identity, text, s.answerRoot(current, event.Role, identity, nil))
}

// Keep the split boundaries and write keys of a partially sent answer when
// the owner changes presentation before the reader retries the event.
func (s *eventSender) textAuthor(ctx context.Context, current conversation.Conversation, event conversation.Event) answerIdentity {
	scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope)
	if !ok {
		return s.worker.answerIdentity(current, event)
	}
	if scope.writes.textAuthor == nil {
		identity := s.worker.answerIdentity(current, event)
		scope.writes.textAuthor = &identity
	}
	return *scope.writes.textAuthor
}

func (s *eventSender) answerRoot(current conversation.Conversation, role conversation.Role, identity answerIdentity, confirmed func(post)) *answerThread {
	identity.props = s.rootProps(identity.props, current.ID, role)
	return &answerThread{rootIdentity: identity, confirmed: func(p post) {
		s.setAnchor(role, p.ID)
		if confirmed != nil {
			confirmed(p)
		}
	}}
}

func (s *eventSender) postAnswer(ctx context.Context, identity answerIdentity, text string, thread *answerThread) eventResult {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	limit := s.postLimit
	if thread != nil && thread.codeQuote {
		limit -= len(codeQuoteStart) + len(codeQuoteEnd)
	}
	width := limit - identity.prefixWidth()
	if thread != nil && thread.root == "" {
		rootWidth := limit - thread.rootIdentity.prefixWidth()
		rootWidth -= min(thread.reserve, max(0, rootWidth-1))
		width = min(width, rootWidth)
	}
	parts := splitAnswer("", text, width)
	if len(parts) == 0 {
		return eventResult{{outcome: deliveryRefused, permanent: true, err: errors.New("post limit is too small for the Mattermost role label")}}
	}
	var result eventResult
	for index, text := range parts {
		sent := s.postAnswerPart(replayTextPart(ctx, index, text), identity, text, thread)
		result = append(result, sent...)
		if !sent.settled() {
			break
		}
	}
	return result
}

func (s *eventSender) postAnswerPart(ctx context.Context, identity answerIdentity, text string, thread *answerThread) eventResult {
	p := post{Message: identity.prefix + text, Props: identity.props, authorFallback: identity.fallback}
	newRoot := thread != nil && thread.root == ""
	if newRoot {
		p.Message, p.Props, p.authorFallback = thread.rootIdentity.prefix+text, thread.rootIdentity.props, thread.rootIdentity.fallback
	} else if thread != nil {
		p.RootID = thread.root
		if thread.written {
			p.Message = text
			p.authorFallback = ""
		}
	}
	if thread != nil && thread.codeQuote {
		p.Message = codeQuoteStart + text + codeQuoteEnd
		if newRoot {
			p.Message = thread.rootIdentity.prefix + p.Message
		}
	}
	result := s.createPost(ctx, p, s.write, newRoot)
	if thread != nil && result.outcome == deliveryConfirmed {
		thread.written = true
	}
	if newRoot && result.outcome == deliveryConfirmed {
		p.ID, thread.root = result.post.ID, result.post.ID
		if thread.confirmed != nil {
			preserveCreateMarker(&p, result.post)
			thread.confirmed(p)
		}
	}
	// A definite 413 refused the entire write. An uncertain write must
	// never be split even if a later RPC returned 413.
	if result.outcome == deliveryRefused && errors.Is(result.err, statusError(http.StatusRequestEntityTooLarge)) {
		runes := []rune(text)
		if half := len(runes) / 2; half > 0 {
			first := s.postAnswerPart(replayPart(ctx, "left"), identity, string(runes[:half]), thread)
			if first.settled() {
				return append(first, s.postAnswerPart(replayPart(ctx, "right"), identity, string(runes[half:]), thread)...)
			}
			return first
		}
	}
	return eventResult{result}
}

type toolCardKey anchorplacement.ToolInvocation[conversation.Role]

type toolCardPost struct {
	post
	unusable bool
	name     string
	input    string
	identity answerIdentity
	clock    *toolClock
}

func (s *eventSender) postTool(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	phase := eventText(event, "phase")
	if phase != "started" && phase != "completed" {
		return nil
	}
	invocation := event.AnchorEvent().Tool
	invocation.ConversationID = current.ID
	key := toolCardKey(invocation)
	canBind := invocation.Identified() && invocation.Turn.ID != ""
	started := s.toolPosts[key]
	if started != nil && phase == "started" {
		return nil // an already displayed start for the same invocation
	}
	if started == nil && phase == "completed" && !toolStartWasFiltered(ctx, event.Seq) {
		var err error
		var unproven bool
		started, unproven, err = s.recoverToolCompletion(ctx, key)
		if err != nil {
			return eventResult{{outcome: deliveryRefused, err: err}}
		}
		if unproven {
			ctx = markUnprovenPost(ctx)
		}
	}
	name := cardPlainText.Replace(eventText(event.ShortView(), "name"))
	input := toolCodeText.Replace(eventText(event, "input"))
	if started != nil {
		if name == "" {
			name = started.name
		}
		if started.input != "" {
			input = started.input
		}
	}
	card := toolCard(event, phase, name, input)
	var clock *toolClock
	if phase == "started" {
		startClock := newToolClock(event, s.toolStreams[event.Role].footerFor(key))
		card.Footer = startClock.footer(time.Now())
		if canBind {
			clock = startClock
		}
	}
	if started != nil {
		s.placement.BindTool(invocation, started.RootID)
		root, _ := s.placement.ToolAnchor(invocation)
		if root == "" {
			root = started.RootID
		}
		if started.unusable {
			confirmed, unproven, err := s.unusableToolCompletionConfirmed(ctx, started.post)
			if err != nil {
				return eventResult{{outcome: deliveryUnconfirmed, err: err}}
			}
			if confirmed {
				return eventResult{{outcome: deliveryConfirmed, post: started.post}}
			}
			if unproven {
				ctx = markUnprovenPost(ctx)
			}
			return s.postToolInThread(toolCompletionReplacement(ctx, started.ID), current, event, key, card, root, nil)
		}
		started.clock.stop()
		p, ok := s.fitCardPost(started.identity, func(width int) outputCard {
			return card.fit(width, started.input != "")
		})
		if !ok {
			return cardSizeRefusal()
		}
		result := s.editReplayPost(ctx, started.ID, p, func(ctx context.Context, update post) error {
			return s.editToolCard(ctx, started, update)
		})
		// Mattermost can reject an edit past its time limit. Only a definite
		// refusal is safe to replace with a separate completion.
		if result.outcome == deliveryRefused {
			if errors.Is(result.err, statusError(http.StatusBadRequest)) {
				s.forgetTool(key)
				return s.postToolInThread(ctx, current, event, key, card, root, nil)
			}
			if postEditMayHaveLostTarget(result.err) && s.postMissing(ctx, started.ID) {
				s.forgetTool(key)
				return s.postToolInThread(ctx, current, event, key, card, root, nil)
			}
		}
		if result.outcome == deliveryConfirmed || result.outcome == deliverySkipped {
			s.forgetTool(key)
		}
		return eventResult{result}
	}
	root := s.placement.Anchor(event.Role)
	if isMarkedPost(ctx) && phase == "completed" {
		root = "" // The missing proof cannot bind this completion to the old thread.
	}
	return s.postToolInThread(ctx, current, event, key, card, root, clock)
}

func (s *eventSender) postToolInThread(ctx context.Context, current conversation.Conversation, event conversation.Event,
	key toolCardKey, card toolOutputCard, root string, clock *toolClock) eventResult {
	identity := s.worker.answerIdentity(current, event)
	if clock != nil {
		if marker := key.invocationMarker(s.generation); marker != "" {
			identity.props[toolInvocationProp] = marker
		}
	}
	p, ok := s.fitCardPost(identity, func(width int) outputCard { return card.fit(width, false) })
	if !ok {
		return cardSizeRefusal()
	}
	needAnchor := !isMarkedPost(ctx) || eventText(event, "phase") != "completed"
	return s.postInThread(ctx, current, event, root, needAnchor, func(root string) eventResult {
		p.RootID = root
		result := s.createPost(ctx, p, s.write, clock != nil)
		if clock != nil && result.outcome == deliveryConfirmed {
			if s.toolPosts == nil {
				s.toolPosts = make(map[toolCardKey]*toolCardPost)
			}
			identity = identity.confirmed(result.post)
			attachment := p.Props["attachments"].([]outputCard)[0]
			p = cardPost(identity, attachment)
			p.ID, p.RootID = result.post.ID, root
			preserveCreateMarker(&p, result.post)
			tool := &toolCardPost{post: p, name: displayedToolName(attachment), input: displayedToolInput(attachment), identity: identity, clock: clock}
			s.toolPosts[key] = tool
			s.placement.BindTool(anchorplacement.ToolInvocation[conversation.Role](key), root)
			s.startToolClock(tool, current, key)
		}
		return eventResult{result}
	})
}

func (s *eventSender) forgetTool(key toolCardKey) {
	delete(s.toolPosts, key)
	s.placement.ForgetTool(anchorplacement.ToolInvocation[conversation.Role](key))
}

func cardPost(identity answerIdentity, card outputCard) post {
	props := maps.Clone(identity.props)
	if props == nil {
		props = make(map[string]any, 1)
	}
	props["attachments"] = []outputCard{card}
	return post{Message: strings.TrimSpace(identity.prefix), Props: props, authorFallback: identity.fallback}
}
