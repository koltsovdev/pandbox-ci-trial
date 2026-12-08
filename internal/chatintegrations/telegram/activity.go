package telegram

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	activityFooterWidth = 320
	activityBodyWidth   = deliveryTextLimit - activityFooterWidth
	rememberedTools     = 256
)

type toolInvocation = anchorplacement.ToolInvocation[conversation.Role]

type activityHistory struct {
	link          linkedRoom
	placement     anchorplacement.Placement[conversation.Role, *activityCard]
	tools         []toolInvocation
	lastConfirmed uint64
	messageFilter chatintegrations.OutputMessageFilter
	lastSkipped   uint64
	restartRead   bool
	restartHead   uint64
	partners      map[string]partnerPost
	status        map[conversation.Role]agentNotice
	compacts      chatintegrations.CompactNotices
	feed          *feedPublication
	fileWaiting   uint64
	single        activityPublication
	plain         plainPublication
	refusal       plainPublication
	file          filePublication
}

type activityCard struct {
	id                int64
	body              agentTextBody
	author            string
	format            agentTextFormat
	running           []runningTool
	orphaned          []runningTool
	tools             int
	final             agentTextBody
	closed            bool
	gone              bool
	thinkingDetails   bool
	replacement       bool
	possibleDuplicate bool
	editSeq           uint64
	edit              textPart
}

type activityPublication struct {
	seq  uint64
	card *activityCard
	part textPart
}

type runningTool struct {
	key     toolInvocation
	name    string
	details string
	started time.Time
}

type activityFooter struct {
	tools     int
	line      string
	final     agentTextBody
	orphaned  []runningTool
	startedAt time.Time
}

func (s *outputSink) activity() *activityHistory {
	history := &s.room.activity
	binding := linkedRoom{s.link, s.generation}
	if history.link != binding {
		*history = activityHistory{link: binding}
	}
	return history
}

func (h *activityHistory) rememberTool(key toolInvocation) {
	if !key.Identified() {
		return
	}
	if _, known := h.placement.ToolAnchor(key); known {
		return
	}
	if len(h.tools) == rememberedTools {
		h.placement.ForgetTool(h.tools[0])
		h.tools = slices.Delete(h.tools, 0, 1)
	}
	h.tools = append(h.tools, key)
}

func (h *activityHistory) setRoot(event anchorplacement.Event[conversation.Role], card *activityCard) {
	h.placement.StartTurn(event.Role, event.Turn)
	if event.Kind == anchorplacement.Thinking {
		h.placement.SetThinkingAnchor(event, card)
	} else {
		h.placement.SetAnchor(event.Role, card)
	}
}

func (s *outputSink) sendAgentText(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	text := eventString(event, "text")
	if strings.TrimSpace(text) == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	history, activity := s.activity(), event.AnchorEvent()
	anchor := history.placement.TurnAnchor(activity)
	peerReply := anchor != nil && !anchor.gone && anchor == history.placement.ReplyAnchor(event.Role)
	author := string(s.worker.outputAuthorLine(current, event))
	parts := renderAgentText(text, activityBodyWidth, textWidth(author)+2)
	if len(parts) == 0 {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	return s.sendFeedParts(ctx, event.Seq, feedPublication{role: event.Role, parts: parts, author: author}, func(card *activityCard, _ int) {
		// A substantive Peer reply remains visible in Telegram, while tools
		// still follow the original Peer anchor as in the shared placement.
		if event.Role.Valid() && !peerReply {
			history.setRoot(activity, card)
		}
	})
}

func (s *outputSink) sendToolActivity(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	activity := event.AnchorEvent()
	activity.Tool.ConversationID = current.ID
	key := activity.Tool
	if !key.Identified() {
		if activity.Phase == "completed" {
			return s.sendToolOutcome(ctx, current, event, "")
		}
		return delivery.Result{Outcome: delivery.Ignored}
	}
	history := s.activity()
	card, known := history.placement.ToolAnchor(key)
	switch activity.Phase {
	case "started":
		if known {
			return delivery.Result{Outcome: delivery.Ignored}
		}
		return s.startToolActivity(ctx, current, event, activity)
	case "completed":
		if known && card == nil {
			return delivery.Result{Outcome: delivery.Ignored}
		}
		result := s.completeToolActivity(ctx, current, event, card, key)
		if result.Outcome == delivery.Delivered {
			history.rememberTool(key)
			history.placement.CompleteTool(key)
		}
		return result
	default:
		return delivery.Result{Outcome: delivery.Ignored}
	}
}

func (s *outputSink) startToolActivity(ctx context.Context, current conversation.Conversation, event conversation.Event,
	activity anchorplacement.Event[conversation.Role]) delivery.Result {
	safe := event.ShortView()
	tool := runningTool{
		key: activity.Tool, name: activityLine(eventString(safe, "name"), 56),
		details: activityLine(eventString(safe, "input"), 110),
		started: event.ToolStartedAt(),
	}
	if tool.name == "" {
		tool.name = "tool"
	}
	if tool.started.IsZero() {
		tool.started = event.At
	}
	history := s.activity()
	card := history.placement.TurnAnchor(activity)
	if card != nil && !card.gone {
		next := *card
		next.running = append(slices.Clone(card.running), tool)
		result := s.editActivity(ctx, card, next)
		if !card.gone {
			if result.Outcome == delivery.Delivered {
				history.rememberTool(tool.key)
				history.placement.BindTool(tool.key, card)
			}
			return result
		}
	}

	card = &activityCard{
		body: plainAgentText("Working…"), author: string(s.worker.outputAuthorLine(current, event)),
		running: []runningTool{tool}, replacement: card != nil && card.gone,
	}
	posted, result := s.sendActivity(ctx, event.Role, card)
	if result.Outcome == delivery.Delivered {
		history.setRoot(activity, posted)
		history.rememberTool(tool.key)
		history.placement.BindTool(tool.key, posted)
	}
	return result
}

func (s *outputSink) completeToolActivity(ctx context.Context, current conversation.Conversation, event conversation.Event,
	card *activityCard, key toolInvocation) delivery.Result {
	if card == nil {
		return s.sendToolOutcome(ctx, current, event, "")
	}
	next := *card
	var name string
	index := slices.IndexFunc(card.running, func(tool runningTool) bool { return tool.key == key })
	if index >= 0 {
		name = card.running[index].name
		next.running = slices.Delete(slices.Clone(card.running), index, index+1)
	}
	if orphan := slices.IndexFunc(card.orphaned, func(tool runningTool) bool { return tool.key == key }); orphan >= 0 {
		name = card.orphaned[orphan].name
		next.orphaned = slices.Delete(slices.Clone(card.orphaned), orphan, orphan+1)
	} else {
		next.tools++
	}
	if !card.gone {
		result := s.editActivity(ctx, card, next)
		if !card.gone {
			return result
		}
	}
	return s.sendToolOutcome(ctx, current, event, name)
}

func (s *outputSink) sendToolOutcome(ctx context.Context, current conversation.Conversation, event conversation.Event, name string) delivery.Result {
	if name == "" {
		name = activityLine(eventString(event.ShortView(), "name"), 56)
	}
	title := "Tool completed"
	if event.Data["is_error"] == true {
		title = "Tool failed"
	}
	if name != "" {
		title += " · " + name
	}
	card := outputCard{title: title}
	card.add("Execution time", chatintegrations.EventDuration(event))
	return s.sendCard(ctx, current, event, card)
}

func (s *outputSink) finishActivityTurn(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	history, activity := s.activity(), event.AnchorEvent()
	anchor := history.placement.TurnAnchor(activity)
	previous := s.retireOtherTurnCards(ctx, activity, anchor)
	if previous.Outcome != delivery.Ignored && previous.Outcome != delivery.Delivered {
		return previous
	}
	partial := previous.Outcome == delivery.Delivered
	var result delivery.Result
	card := turnCard(event)
	fold := activity.Status == "completed" || activity.Status == "interrupted"
	if anchor != nil && !anchor.gone {
		var final agentTextBody
		if fold {
			final = turnFooter(card)
		}
		result = s.closeActivity(ctx, anchor, final)
		if result.Outcome != delivery.Delivered && !anchor.gone {
			result.PartiallyDelivered = partial
			return result
		}
		partial = partial || result.Outcome == delivery.Delivered
	}
	if !fold || anchor == nil || anchor.gone {
		result = s.sendCard(ctx, current, event, card)
	} else if label, text := localCommandResult(event); text != "" {
		// The anchored footer already records Done. Keep a substantive
		// command result visible without a second Done card.
		result = s.sendCard(ctx, current, event, outputCard{title: label, fields: []cardField{{value: text}}})
	}
	if result.Outcome != delivery.Delivered {
		result.PartiallyDelivered = partial
		s.refusalAfterPrefix = result.Permanent && partial
		return result
	}
	history.endActivityTurn(activity)
	return result
}

func (s *outputSink) retireOtherTurnCards(ctx context.Context, activity anchorplacement.Event[conversation.Role], anchor *activityCard) delivery.Result {
	history := s.activity()
	result := delivery.Result{Outcome: delivery.Ignored}
	// An earlier root can still have a tool in flight when Thinking or a
	// reply opens a new one. Stop displaying it as Running on turn end.
	for _, key := range history.tools {
		if key.Role != activity.Role || key.Turn != activity.Turn {
			continue
		}
		card, _ := history.placement.ToolAnchor(key)
		if card == nil || card == anchor || card.closed || card.gone ||
			!slices.ContainsFunc(card.running, func(tool runningTool) bool { return tool.key.Turn == activity.Turn }) {
			continue
		}
		update := s.closeActivity(ctx, card, agentTextBody{})
		if update.Outcome != delivery.Delivered && !card.gone {
			update.PartiallyDelivered = result.Outcome == delivery.Delivered
			return update
		}
		if update.Outcome == delivery.Delivered {
			result = update
		}
	}
	return result
}

func (history *activityHistory) endActivityTurn(activity anchorplacement.Event[conversation.Role]) {
	if open, ok := history.placement.OpenTurn(activity.Role); ok && open == activity.Turn {
		history.placement.EndTurn(activity.Role)
	}
}

func (s *outputSink) closeActivity(ctx context.Context, card *activityCard, final agentTextBody) delivery.Result {
	if card.closed && card.final.plain == final.plain && card.final.rich == final.rich {
		return delivery.Result{Outcome: delivery.Delivered}
	}
	next := *card
	next.closed, next.final = true, final
	next.endTools(func(runningTool) bool { return true })
	return s.editActivity(ctx, card, next)
}

func activityLine(value string, width int) string {
	return fitText(cardPlainText.Replace(strings.Join(strings.Fields(value), " ")), width)
}

func (c activityCard) footer() activityFooter {
	footer := activityFooter{tools: c.tools, final: c.final}
	if c.closed || len(c.running) == 0 {
		return footer
	}
	tool := c.running[len(c.running)-1]
	footer.line = "Running " + tool.name
	if tool.details != "" {
		footer.line += " " + tool.details
	}
	if extra := len(c.running) - 1; extra > 0 {
		footer.line += fmt.Sprintf(" · +%d running", extra)
	}
	footer.startedAt = tool.started
	return footer
}

func renderActivityFooter(body agentTextBody, author string, footer activityFooter) agentTextRender {
	var lines []string
	if footer.tools > 0 {
		lines = append(lines, fmt.Sprintf("Tools · %d", footer.tools))
	}
	remaining := activityFooterWidth - 2 - textWidth(strings.Join(lines, "\n")) - textWidth(footer.line) - footer.final.width - 2
	if !footer.startedAt.IsZero() {
		remaining -= textWidth(" · started 15:04 UTC")
	}
	lines = append(lines, orphanToolRows(footer.orphaned, remaining)...)
	if footer.line != "" {
		lines = append(lines, footer.line)
	}
	content := activityFooterContent(strings.Join(lines, "\n"), footer.final)
	if footer.final.width != 0 && body.width != 0 {
		// Adjacent rich paragraphs do not carry an empty line. Keep a
		// nonbreaking space on the first line of the folded footer.
		content.rich = "&nbsp;<br>" + content.rich
	}
	// The client renders the timestamp relative to the current time. No
	// background writes can outpace a confirmed outcome or a relink.
	return composeAgentText(body, author, content, footer.startedAt)
}

func activityFooterContent(prefix string, final agentTextBody) agentTextBody {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return final
	}
	if final.width != 0 {
		prefix += "\n"
	}
	prefix = cardPlainText.Replace(prefix)
	width := textWidth(prefix)
	return agentTextBody{
		plain: prefix + final.plain, rich: richTextWithBreaks(prefix) + final.rich,
		entities: appendShiftedEntities(nil, final.entities, width), width: width + final.width,
	}
}

func (card activityCard) content() agentTextRender {
	footer := card.footer()
	footer.orphaned = card.orphaned
	content := renderActivityFooter(card.body, card.author, footer)
	if card.possibleDuplicate {
		content = content.markPossibleDuplicate()
	}
	return content
}

func (s *outputSink) sendActivity(ctx context.Context, role conversation.Role, card *activityCard) (*activityCard, delivery.Result) {
	pending := &s.activity().single
	if pending.card == nil || pending.seq != s.eventSeq {
		*pending = activityPublication{seq: s.eventSeq, card: card}
	}
	result := s.createActivity(ctx, role, pending.card, false, s.isRetainedHead(s.eventSeq), &pending.part)
	return pending.card, result
}

func (s *outputSink) createActivity(ctx context.Context, role conversation.Role, card *activityCard, visiblePrefix, retainedHead bool, part *textPart) delivery.Result {
	if part.terminal() {
		return part.result
	}
	marked := part.state == textPartUncertain || retainedHead
	card.possibleDuplicate = card.possibleDuplicate || marked
	contentFallback := card.replacement || part.state == textPartUncertain
	posted, format, result := s.createAgentText(ctx, card.content(), card.format, visiblePrefix, contentFallback)
	card.format = format
	result.PartiallyDelivered = result.Outcome != delivery.Delivered && visiblePrefix
	result = s.finishMarkedCreate(s.eventSeq, marked, result)
	result = part.observe(result, true)
	if result.Outcome == delivery.Delivered {
		card.id = posted.ID
		s.rememberAgentPost(card.id, role)
	}
	return result
}

func (s *outputSink) editActivity(ctx context.Context, card *activityCard, next activityCard) delivery.Result {
	if card.editSeq != s.eventSeq {
		card.editSeq, card.edit = s.eventSeq, textPart{}
	}
	if card.edit.state == textPartRefused {
		return card.edit.result
	}
	result := delivery.Result{Outcome: delivery.Delivered}
	before, after := card.content(), next.content()
	if card.edit.state == textPartUncertain || before.plain != after.plain || before.rich != after.rich || !slices.Equal(before.entities, after.entities) {
		next.format, result = s.editAgentText(ctx, card.id, after, card.format, card.edit.state == textPartUncertain)
		card.format = next.format
	}
	lost := card.id > 0 && lostAgentTextTarget(result)
	result = card.edit.observeEdit(result, lost)
	if lost && result.Outcome == delivery.Refused {
		card.gone = true
	}
	if result.Outcome == delivery.Delivered {
		next.editSeq, next.edit = s.eventSeq, textPart{}
		*card = next
	}
	return result
}
