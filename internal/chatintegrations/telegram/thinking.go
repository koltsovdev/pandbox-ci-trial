package telegram

import (
	"context"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (s *outputSink) sendThinking(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	text := eventString(event, "text")
	if !event.Role.Valid() || strings.TrimSpace(text) == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	const title = "Thinking"
	activity, history := event.AnchorEvent(), s.activity()
	onPost := func(card *activityCard, _ int) { history.setRoot(activity, card) }
	if history.feed != nil && history.feed.seq == event.Seq {
		return s.sendFeedParts(ctx, event.Seq, feedPublication{}, onPost)
	}
	head := history.placement.ThinkingAnchor(activity)
	if head != nil && !head.thinkingDetails {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	prefs := s.worker.outputPresentation()
	author := string(telegramAuthorLine(current, event, prefs.AuthorDisplay))
	format := agentTextRich
	if head == nil && !prefs.ThinkingDetails {
		return s.sendFeedParts(ctx, event.Seq, feedPublication{role: event.Role, author: author,
			parts: []agentTextBody{titleAgentText(title)}}, onPost)
	}
	if head != nil && !head.gone {
		author, format = head.author, head.format
	}
	width := thinkingTextLimit - activityFooterWidth - textWidth(author) - 2
	parts := renderAgentTextWithBlockReserve(text, width, len(title)+2, 1)
	if len(parts) == 0 {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	if head != nil && !head.gone && len(parts) == 1 {
		body := head.body.append(parts[0])
		if body.fits(width) {
			next := *head
			next.body = body
			result := s.editActivity(ctx, head, next)
			if !head.gone && !(result.Outcome == delivery.Refused && result.Permanent) {
				return result
			}
		}
	}

	// Keep the previous card intact when the next block needs a new root.
	for i, part := range parts {
		parts[i] = titleAgentText(title).append(part)
	}
	return s.sendFeedParts(ctx, event.Seq, feedPublication{role: event.Role, parts: parts, author: author,
		format: format, thinkingDetails: true, replacement: head != nil && head.gone}, onPost)
}
