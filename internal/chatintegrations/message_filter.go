package chatintegrations

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

// OutputMessageFilter holds a reader's presentation decision across retries of
// the same event, including after a partially confirmed provider write.
type OutputMessageFilter struct {
	seq      uint64
	disabled installation.ChatMessageFilter
	visible  bool
}

func (f *OutputMessageFilter) ForEvent(ctx context.Context, event conversation.Event, disabled installation.ChatMessageFilter,
	lookup func(context.Context, string) (conversation.Message, error),
) (visible bool, applied installation.ChatMessageFilter, err error) {
	if event.Seq != 0 && event.Seq == f.seq {
		return f.visible, f.disabled, nil
	}
	visible, err = allowsChatMessage(ctx, disabled, lookup, event)
	if err == nil {
		*f = OutputMessageFilter{seq: event.Seq, disabled: disabled, visible: visible}
	}
	return visible, disabled, err
}

const DeliveryMessageReadTimeout = 10 * time.Second

var ErrMessageFilterLookup = errors.New("could not read the original conversation message for its output filter")

// allowsChatMessage uses the same two axes as the feed: the source, and
// whether the row is a tool call. Thinking follows the agent that produced
// it. Owner input, Primary replies and required file exports stay visible.
func allowsChatMessage(ctx context.Context, disabled installation.ChatMessageFilter,
	lookup func(context.Context, string) (conversation.Message, error), event conversation.Event,
) (bool, error) {
	if disabled == 0 {
		return true, nil
	}
	if isDeliveryOutcome(event.Type) {
		const optionalOrigins = installation.ChatMessagePeer | installation.ChatMessageBetweenAgents
		if disabled&optionalOrigins == 0 {
			return true, nil
		}
		id, _ := event.Data["message_id"].(string)
		if id == "" {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(ctx, DeliveryMessageReadTimeout)
		defer cancel()
		message, err := lookup(ctx, id)
		if errors.Is(err, conversation.ErrNotFound) {
			return false, nil // No retained original from which to derive a visible update.
		}
		if err != nil {
			return false, ErrMessageFilterLookup
		}
		if message.Outside != nil {
			return disabled&installation.ChatMessageBetweenAgents == 0, nil
		}
		if message.From == "" {
			return true, nil // Owner or API client input can target either agent.
		}
		return disabled&messageSource(message.From, message.To, "") == 0, nil
	}
	return disabled&chatMessageSource(event) == 0, nil
}

func isDeliveryOutcome(kind string) bool {
	switch kind {
	case conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown:
		return true
	}
	return false
}

func chatMessageSource(event conversation.Event) installation.ChatMessageFilter {
	switch event.Type {
	case conversation.EventSandboxMessage, conversation.EventSandboxMessageRefused:
		return installation.ChatMessageBetweenAgents
	case conversation.EventMessageSending, conversation.EventMessageRequeued, conversation.EventMessageEdited:
		return 0 // The adapters do not publish these updates.
	case conversation.EventUserInput, conversation.EventAgentFileExport, conversation.EventAgentStream:
		return 0
	case conversation.EventMessage, conversation.EventMessageRefused:
		from, _ := event.Data["from"].(string)
		to, _ := event.Data["to"].(string)
		return messageSource(conversation.Role(from), conversation.Role(to), event.Role)
	case conversation.EventAgentTool:
		return roleSource(event.Role) | installation.ChatMessageTools
	case conversation.EventAgentText, conversation.EventAgentTurn, conversation.EventAgentTodo,
		conversation.EventAgentCompact, conversation.EventAgentReasoning, conversation.EventUserQuestion:
		return roleSource(event.Role)
	default:
		return installation.ChatMessageSystem
	}
}

func messageSource(from, to, fallback conversation.Role) installation.ChatMessageFilter {
	if from.Valid() {
		if to.Valid() && from != to {
			return installation.ChatMessageBetweenAgents
		}
		return roleSource(from)
	}
	return roleSource(fallback)
}

func roleSource(role conversation.Role) installation.ChatMessageFilter {
	switch role {
	case conversation.Primary:
		return 0
	case conversation.Peer:
		return installation.ChatMessagePeer
	default:
		return installation.ChatMessageSystem
	}
}
