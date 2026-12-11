package mattermost

import (
	"context"
	"errors"
	"fmt"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const sandboxRecoveryRequired = chatintegrations.SandboxRecoveryRequired

var errDeliveryNoticeLookup = errors.New("could not read conversation message for its delivery notice")

func (s *eventSender) postConversationStatus(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	if notice := chatintegrations.SandboxDeletionNotice(event); notice != "" {
		return eventResult{s.createPost(ctx, post{Message: notice}, s.write, true)}
	}
	status := conversation.Status(eventText(event, "status"))
	reason := eventText(event, "reason")
	switch {
	case status == conversation.StatusActive && reason == "sandbox_ready", status == conversation.StatusFailed:
		notice := creationNotice(current, string(status), reason)
		return eventResult{s.createPost(ctx, post{Message: notice}, s.write, true)}
	default:
		return nil
	}
}

func (s *eventSender) postCancelOutcome(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	if eventText(event, "kind") != conversation.OperationCancel || eventText(event, "message_id") != "" || !event.Role.Valid() {
		return nil
	}
	agent := agentDisplayName(chatintegrations.AnswerAgentSpec(current, event))
	text := chatintegrations.CancelOutcome(eventText(event, "state"), agent)
	if text == "" {
		return nil
	}
	return eventResult{s.createPost(ctx, post{Message: text}, s.write, true)}
}

func (s *eventSender) postDeliveryOutcome(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	editOnly := eventText(event, "reason") == conversation.ReasonSandboxClosed
	if result := s.updatePartnerDelivery(ctx, event, editOnly); len(result) != 0 {
		return result
	}
	if !chatintegrations.NeedsOwnerDeliveryNotice(event) {
		return nil
	}
	messageID := eventText(event, "message_id")
	if messageID == "" {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, chatintegrations.DeliveryMessageReadTimeout)
	defer cancel()
	message, err := s.worker.service.deps.Conversations.Message(readCtx, s.worker.owner, current.ID, messageID)
	if errors.Is(err, conversation.ErrNotFound) {
		return nil
	}
	if err != nil {
		// No notice was attempted. Retry the lookup at the same sequence.
		return eventResult{{outcome: deliveryDeferred, err: fmt.Errorf("%w: %w", errDeliveryNoticeLookup, err)}}
	}
	notice := chatintegrations.OwnerDeliveryNotice(current, message, event, deliveryReason(event))
	if notice == "" {
		return nil
	}
	return eventResult{s.createPost(ctx, post{Message: notice}, s.write, true)}
}

func deliveryReason(event conversation.Event) string {
	return cutCardText(cardPlainText.Replace(chatintegrations.DeliveryReason(eventText(event, "reason"))), partnerReasonLimit)
}

func (s *eventSender) postMessageRefused(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	text, followsSender := chatintegrations.PairMessageRefusal(current, event)
	if text == "" {
		return nil
	}
	if followsSender {
		return s.postAgentThreadNotice(ctx, current, event, text)
	}
	return eventResult{s.createPost(ctx, post{Message: text}, s.write, true)}
}

func (s *eventSender) postAgentThreadNotice(ctx context.Context, current conversation.Conversation, event conversation.Event, text string) eventResult {
	return s.postInThread(ctx, current, event, s.placement.Anchor(event.Role), true, func(root string) eventResult {
		return eventResult{s.createPost(ctx, post{RootID: root, Message: text}, s.write, true)}
	})
}
