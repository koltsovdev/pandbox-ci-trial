package telegram

import (
	"context"
	"html"
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (s *outputSink) sendWebInput(ctx context.Context, event conversation.Event) delivery.Result {
	title := plainAgentText("Message from the web:")
	var parts []agentTextBody
	for _, text := range splitText(cardPlainText.Replace(event.WebInputText()), deliveryTextLimit-title.width-2) {
		width := textWidth(text)
		parts = append(parts, agentTextBody{plain: text, rich: "<pre>" + html.EscapeString(text) + "</pre>", width: width, blocks: 1,
			entities: []agentTextEntity{{Type: "pre", Length: width}}})
	}
	if len(parts) != 0 {
		parts[0] = title.append(parts[0])
	}
	return s.sendFeedParts(ctx, event.Seq, feedPublication{parts: parts}, nil)
}

const (
	// The conversation has at most 20 unconfirmed messages per recipient.
	// Leave room for older unmatched events when replay encounters a gap.
	maxPendingPartnerPosts = 64
	partnerReasonWidth     = 96
	feedAddressWidth       = 256
)

type partnerPost struct {
	card      *activityCard
	address   string
	body      agentTextBody
	recipient conversation.Role
}

type feedPublication struct {
	seq             uint64
	parts           []agentTextBody
	role            conversation.Role
	author          string
	next            int
	delivered       bool
	format          agentTextFormat
	thinkingDetails bool
	replacement     bool
	onPost          func(*activityCard, int)
	part            textPart
}

// Telegram continuations are separate posts. After a confirmed prefix, a
// reader Resume keeps its exact split, author and first root.
func (s *outputSink) sendFeedParts(ctx context.Context, seq uint64, pending feedPublication,
	onPost func(*activityCard, int)) delivery.Result {
	history := s.activity()
	publication := history.feed
	if publication == nil || publication.seq != seq {
		if len(pending.parts) == 0 {
			return delivery.Result{Outcome: delivery.Ignored}
		}
		publication = &pending
		publication.seq = seq
		publication.onPost = onPost
		history.feed = publication
	}
	// The checkpoint covers the whole event. After a cold start, any part
	// of the retained head could already have been sent.
	retainedHead := s.isRetainedHead(seq)
	for publication.next < len(publication.parts) {
		card := &activityCard{body: publication.parts[publication.next], author: publication.author,
			format: publication.format, thinkingDetails: publication.thinkingDetails, replacement: publication.replacement}
		result := s.createActivity(ctx, publication.role, card, publication.delivered, retainedHead, &publication.part)
		publication.format = card.format
		switch result.Outcome {
		case delivery.Delivered:
			publication.delivered = true
			if publication.onPost != nil {
				publication.onPost(card, publication.next)
			}
		case delivery.Skipped:
			// This post used its marked recovery. Continue with the unsent parts.
		default:
			result.PartiallyDelivered = publication.delivered
			s.refusalAfterPrefix = result.Permanent && result.PartiallyDelivered
			return result
		}
		publication.next++
		publication.part = textPart{}
	}
	history.feed = nil
	if !publication.delivered {
		return delivery.Result{Outcome: delivery.Skipped}
	}
	return delivery.Result{Outcome: delivery.Delivered}
}

func (s *outputSink) sendPartnerMessage(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	_, to, ok := chatintegrations.PairMessageRoles(current, event)
	input := eventString(event, "text")
	if !ok || strings.TrimSpace(input) == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	id := eventString(event, "message_id")
	history := s.activity()
	if _, exists := history.partners[id]; exists && (history.feed == nil || history.feed.seq != event.Seq) {
		return delivery.Result{Outcome: delivery.Ignored}
	}

	address := activityLine(chatintegrations.AgentDisplayName(chatintegrations.AnswerAgentSpec(current, event))+
		" → "+chatintegrations.AgentDisplayName(current.View(to).Spec), feedAddressWidth)
	header := plainAgentText(address + " · accepted by Pandbox")
	author := string(s.worker.outputAuthorLine(current, event))
	if history.feed != nil && history.feed.seq == event.Seq {
		author = history.feed.author
	}
	parts := renderAgentTextWithBlockReserve(input, activityBodyWidth, textWidth(author)+header.width+partnerReasonWidth+4, header.blocks)
	var body agentTextBody
	if len(parts) != 0 {
		body = parts[0]
		parts[0] = header.append(body)
	} else {
		parts = []agentTextBody{header}
	}
	return s.sendFeedParts(ctx, event.Seq, feedPublication{role: event.Role, parts: parts, author: author}, func(card *activityCard, index int) {
		if index != 0 {
			return
		}
		history.setRoot(event.AnchorEvent(), card)
		if id != "" && len(history.partners) < maxPendingPartnerPosts {
			if history.partners == nil {
				history.partners = make(map[string]partnerPost)
			}
			history.partners[id] = partnerPost{card: card, address: address, body: body, recipient: to}
		}
	})
}

func (s *outputSink) partnerPostForOutcome(event conversation.Event) (partnerPost, bool) {
	entry, ok := s.activity().partners[eventString(event, "message_id")]
	to := eventString(event, "to")
	return entry, ok && event.Role == entry.recipient && (to == "" || to == string(entry.recipient))
}

func (s *outputSink) updatePartnerPost(ctx context.Context, event conversation.Event, editOnly bool) delivery.Result {
	history := s.activity()
	id := eventString(event, "message_id")
	entry, ok := s.partnerPostForOutcome(event)
	if !ok {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	var status string
	switch event.Type {
	case conversation.EventMessageDelivered:
		status = "delivered"
	case conversation.EventMessageDropped:
		status = "not delivered"
	case conversation.EventMessageUnknown:
		status = "delivery unknown"
	default:
		return delivery.Result{Outcome: delivery.Ignored}
	}
	if reason := activityLine(chatintegrations.DeliveryReason(eventString(event, "reason")), partnerReasonWidth); !editOnly && reason != "" {
		status += ": " + reason
	}
	header := plainAgentText(entry.address + " · " + status)
	var result delivery.Result
	if !entry.card.gone {
		next := *entry.card
		next.body = header.append(entry.body)
		result = s.editActivity(ctx, entry.card, next)
	}
	if entry.card.gone {
		if editOnly {
			delete(history.partners, id)
			return delivery.Result{Outcome: delivery.Skipped}
		}
		_, result = s.sendActivity(ctx, entry.recipient.Other(), &activityCard{
			body: header, author: entry.card.author, format: entry.card.format, replacement: true,
		})
	}
	if result.Outcome == delivery.Delivered {
		delete(history.partners, id)
		if turn, _ := history.placement.OpenTurn(entry.recipient); event.Type == conversation.EventMessageDelivered && turn.ID == "" {
			history.placement.ClearAnchor(entry.recipient)
		}
	}
	return result
}

func (s *outputSink) sendSandboxMessage(ctx context.Context, event conversation.Event) delivery.Result {
	address := chatintegrations.SandboxMessageHeader(event)
	if address == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	title := plainAgentText(address + ":")
	parts := renderAgentTextWithBlockReserve(eventString(event, "text"), deliveryTextLimit, title.width+2, title.blocks)
	if len(parts) == 0 {
		parts = []agentTextBody{title}
	} else {
		parts[0] = prependFeedAddress(title, parts[0])
	}
	// A sandbox message has its own neutral root. Neither participant
	// owns the message or its continuations.
	return s.sendFeedParts(ctx, event.Seq, feedPublication{parts: parts}, nil)
}

func prependFeedAddress(title, body agentTextBody) agentTextBody {
	paragraph, inline := strings.CutPrefix(body.rich, "<p>")
	if !inline {
		return title.append(body)
	}
	offset := title.width + 1
	body.rich = strings.TrimSuffix(title.rich, "</p>") + " " + paragraph
	body.plain = title.plain + " " + body.plain
	body.width += offset
	body.entities = slices.Clone(body.entities)
	for i := range body.entities {
		body.entities[i].Offset += offset
	}
	return body
}

func (s *outputSink) sendMessageRefusal(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	text, followsSender := chatintegrations.PairMessageRefusal(current, event)
	if text == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	activity := event.AnchorEvent()
	history := s.activity()
	anchor := history.placement.TurnAnchor(activity)
	// Existing activity retains its anchor. With none, the standalone
	// refusal serves as the sender's working root.
	var onRoot func(*activityCard)
	if followsSender && (anchor == nil || anchor.gone) {
		onRoot = func(card *activityCard) { history.setRoot(activity, card) }
	}
	return s.sendFeedNotice(ctx, current, event, text, onRoot)
}

func (s *outputSink) sendFeedNotice(ctx context.Context, current conversation.Conversation, event conversation.Event,
	text string, onRoot func(*activityCard)) delivery.Result {
	author := string(s.worker.outputAuthorLine(current, event))
	parts := splitText(cardPlainText.Replace(text), activityBodyWidth-textWidth(author)-2)
	bodies := make([]agentTextBody, 0, len(parts))
	for _, part := range parts {
		bodies = append(bodies, plainAgentText(part))
	}
	return s.sendFeedParts(ctx, event.Seq, feedPublication{role: event.Role, parts: bodies, author: author}, func(card *activityCard, index int) {
		if index == 0 && onRoot != nil {
			onRoot(card)
		}
	})
}
