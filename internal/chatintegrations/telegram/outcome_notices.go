package telegram

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const deliveryNoticeKind = "outcome"

var errDeliveryNoticeLookup = errors.New("could not read conversation message for its delivery notice")

func (s *outputSink) sendDeliveryOutcome(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	id := eventString(event, "message_id")
	if id == "" || !chatintegrations.NeedsOwnerDeliveryNotice(event) {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	if pending := s.activity().plain; event.Seq != 0 && pending.seq == event.Seq && pending.kind == deliveryNoticeKind {
		return s.writePlain(ctx, event.Seq, deliveryNoticeKind, pending.request, false)
	}
	read, cancel := context.WithTimeout(ctx, chatintegrations.DeliveryMessageReadTimeout)
	input, err := s.worker.service.deps.Conversations.Message(read, s.worker.owner, current.ID, id)
	cancel()
	if errors.Is(err, conversation.ErrNotFound) {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	if err != nil || input.ID != id {
		return delivery.Result{Outcome: delivery.Deferred, Err: errDeliveryNoticeLookup}
	}
	reason := activityLine(chatintegrations.DeliveryReason(eventString(event, "reason")), partnerReasonWidth)
	text := chatintegrations.OwnerDeliveryNotice(current, input, event, reason)
	if text == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	request := sendMessage{Text: fitText(cardPlainText.Replace(text), deliveryTextLimit)}
	if messageID := s.marks.messageID(id); input.Outside == nil && messageID > 0 {
		request.Reply = &replyParameters{MessageID: messageID, AllowWithoutReply: true}
	}
	return s.writePlain(ctx, event.Seq, deliveryNoticeKind, request, false)
}
