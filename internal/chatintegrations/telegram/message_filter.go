package telegram

import (
	"context"
	"slices"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (s *outputSink) finishFilteredEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	history := s.activity()
	switch event.Type {
	case conversation.EventAgentStatus:
		history.observeAgentStatus(current, event)
	case conversation.EventAgentCompact:
		history.placement.ApplyBoundary(event.AnchorEvent())
	case conversation.EventAgentReasoning:
		history.placement.BreakThinking()
	case conversation.EventAgentTurn:
		s.observePlanTurn(current.ID, event)
		if eventString(event, "phase") == "completed" {
			return s.finishFilteredTurn(ctx, event)
		}
	case conversation.EventAgentTool:
		if eventString(event, "phase") == "completed" {
			return s.finishFilteredTool(ctx, current.ID, event)
		}
	case conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown:
		s.marks.settle(eventString(event, "message_id"))
		if result := s.updatePartnerPost(ctx, event, true); result.Outcome != delivery.Ignored {
			return result
		}
	}
	return delivery.Result{Outcome: delivery.Skipped}
}

func (s *outputSink) finishFilteredTurn(ctx context.Context, event conversation.Event) delivery.Result {
	history, activity := s.activity(), event.AnchorEvent()
	anchor := history.placement.TurnAnchor(activity)
	result := s.retireOtherTurnCards(ctx, activity, anchor)
	if result.Outcome != delivery.Ignored && result.Outcome != delivery.Delivered {
		return result
	}
	if anchor != nil && !anchor.gone && !anchor.closed && len(anchor.running) != 0 {
		update := s.closeActivity(ctx, anchor, agentTextBody{})
		if !anchor.gone {
			if update.Outcome != delivery.Delivered {
				update.PartiallyDelivered = result.Outcome == delivery.Delivered
				return update
			}
			result = update
		}
	}
	history.endActivityTurn(activity)
	if result.Outcome == delivery.Ignored {
		result.Outcome = delivery.Skipped
	}
	return result
}

// Retire an already published tool without revealing its filtered outcome.
func (s *outputSink) finishFilteredTool(ctx context.Context, conversationID string, event conversation.Event) delivery.Result {
	history := s.activity()
	key := event.AnchorEvent().Tool
	key.ConversationID = conversationID
	card, _ := history.placement.ToolAnchor(key)
	skipped := delivery.Result{Outcome: delivery.Skipped}
	if card == nil || card.gone {
		return skipped
	}
	next := *card
	if index := slices.IndexFunc(card.running, func(tool runningTool) bool { return tool.key == key }); index >= 0 {
		next.running = slices.Delete(slices.Clone(card.running), index, index+1)
		next.tools++
		result := s.editActivity(ctx, card, next)
		if !card.gone && result.Outcome != delivery.Delivered {
			return result
		}
		history.placement.CompleteTool(key)
		if !card.gone {
			return result
		}
	}
	return skipped
}
