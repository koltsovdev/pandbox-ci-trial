package mattermost

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

const rememberedHiddenToolStarts = 256

func (s replaySink) chatOutputVisibility(ctx context.Context, current conversation.Conversation, event conversation.Event) (bool, installation.ChatMessageFilter, error) {
	return s.writes.messageFilter.ForEvent(ctx, event, s.worker.outputPresentation().DisabledMessageSources,
		func(ctx context.Context, id string) (conversation.Message, error) {
			if entry, ok := s.partnerPostForOutcome(event); ok {
				return conversation.Message{From: entry.recipient.Other(), To: entry.recipient}, nil
			}
			return s.worker.service.deps.Conversations.Message(ctx, s.worker.owner, current.ID, id)
		})
}

func (s replaySink) sendChatOutput(ctx context.Context, current conversation.Conversation, event conversation.Event, visible bool, disabled installation.ChatMessageFilter) delivery.Result {
	s.writes.observeToolVisibility(current.ID, event, visible)
	if visible {
		mode := outputWithNotices
		if disabled&installation.ChatMessageSystem != 0 {
			mode = outputWithoutNotices
		}
		return s.sendOutput(ctx, current, event, eventOutput{mode, func() eventResult {
			return s.send(ctx, current, event)
		}})
	}
	return s.sendOutput(ctx, current, event, eventOutput{outputFiltered, func() eventResult {
		return s.finishFilteredEvent(ctx, current, event)
	}})
}

func (s replaySink) finishFilteredEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	s.applyUnrenderedBoundary(current, event)
	switch event.Type {
	case conversation.EventAgentTurn:
		s.observePlanTurn(current.ID, event)
	case conversation.EventAgentReasoning:
		s.placement.BreakThinking()
	case conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown:
		return s.updatePartnerDelivery(ctx, event, true)
	case conversation.EventAgentTool:
		return s.finishFilteredTool(ctx, current.ID, event)
	}
	return nil
}

func (s replaySink) finishFilteredTool(ctx context.Context, conversationID string, event conversation.Event) eventResult {
	invocation := event.AnchorEvent().Tool
	invocation.ConversationID = conversationID
	key := toolCardKey(invocation)
	if eventText(event, "phase") != "completed" {
		return nil
	}
	tool := s.toolPosts[key]
	if tool == nil || tool.unusable {
		return nil
	}
	defer s.forgetTool(key)
	return eventResult{s.finishToolEditOnly(ctx, tool, "", "Finished")}
}

// Only unsettled starts occupy the bounded set. The most recent completion
// remains available if the provider or the link checkpoint needs a retry.
func (w *replayWrites) observeToolVisibility(conversationID string, event conversation.Event, visible bool) {
	if event.Type != conversation.EventAgentTool {
		return
	}
	invocation := event.AnchorEvent().Tool
	invocation.ConversationID = conversationID
	if !invocation.Identified() {
		return
	}
	key := toolCardKey(invocation)
	switch eventText(event, "phase") {
	case "started":
		if visible {
			delete(w.hiddenToolStarts, key)
		} else {
			w.rememberHiddenToolStart(key, event.Seq)
		}
	case "completed":
		if _, hidden := w.hiddenToolStarts[key]; hidden {
			delete(w.hiddenToolStarts, key)
			w.hiddenToolResult = event.Seq
		}
	}
}

func (w *replayWrites) rememberHiddenToolStart(key toolCardKey, seq uint64) {
	if w.hiddenToolStarts == nil {
		w.hiddenToolStarts = make(map[toolCardKey]uint64)
	}
	if _, known := w.hiddenToolStarts[key]; known {
		return
	}
	if len(w.hiddenToolStarts) == rememberedHiddenToolStarts {
		var oldest toolCardKey
		oldestSeq := ^uint64(0)
		for candidate, started := range w.hiddenToolStarts {
			if started < oldestSeq {
				oldest, oldestSeq = candidate, started
			}
		}
		delete(w.hiddenToolStarts, oldest)
	}
	w.hiddenToolStarts[key] = seq
}

func toolStartWasFiltered(ctx context.Context, seq uint64) bool {
	scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope)
	return ok && seq != 0 && scope.writes.hiddenToolResult == seq
}
