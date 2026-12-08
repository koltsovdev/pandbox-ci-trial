package mattermost

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (s *eventSender) postCompact(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	notice, ok := chatintegrations.DescribeCompaction(current, event)
	if !ok || s.compacts.Seen(event.Role, notice.ID) {
		return nil
	}
	card := newOutputCard("Context compacted", "#E67E22")
	card.Text = notice.Text
	card.addField("Trigger", notice.Trigger, true)
	card.addField("Model", notice.Model, true)
	result := s.postCard(ctx, current, event, card, "")
	if result[0].outcome == deliveryConfirmed {
		s.compacts.Remember(event.Role, notice.ID)
	}
	return result
}
