package telegram

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (s *outputSink) sendCompact(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	notice, ok := chatintegrations.DescribeCompaction(current, event)
	history := s.activity()
	if !ok || history.compacts.Seen(event.Role, notice.ID) {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	card := outputCard{title: "Context compacted"}
	card.add("", notice.Text)
	card.add("Trigger", notice.Trigger)
	card.add("Model", notice.Model)
	author := string(s.worker.outputAuthorLine(current, event))
	content := plainAgentText(renderCard("", card))
	_, result := s.sendActivity(ctx, event.Role, &activityCard{body: content, author: author})
	if result.Outcome == delivery.Delivered {
		history.compacts.Remember(event.Role, notice.ID)
		history.placement.Observe(event.AnchorEvent())
	}
	return result
}
