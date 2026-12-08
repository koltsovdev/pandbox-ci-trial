package installation

import (
	"context"
	"encoding/json"
	"errors"
)

type ChatProvider string

const (
	ChatMattermost ChatProvider = "mattermost"
	ChatTelegram   ChatProvider = "telegram"
)

type ChatAuthorDisplay string

const (
	ChatAuthorAutomatic ChatAuthorDisplay = "automatic"
	ChatAuthorLine      ChatAuthorDisplay = "line"
	ChatAuthorBot       ChatAuthorDisplay = "bot_only"
)

var ErrInvalidChatPresentation = errors.New("invalid chat presentation settings")

type ChatPresentation struct {
	ThinkingDetails        bool              `json:"thinking_details"`
	AuthorDisplay          ChatAuthorDisplay `json:"author_display"`
	DisabledMessageSources ChatMessageFilter `json:"disabled_message_sources"`
}

type ChatPresentationPatch struct {
	ThinkingDetails        *bool              `json:"thinking_details,omitempty" bson:"thinking_details,omitempty"`
	AuthorDisplay          ChatAuthorDisplay  `json:"author_display,omitempty" bson:"author_display,omitempty"`
	DisabledMessageSources *ChatMessageFilter `json:"disabled_message_sources,omitempty" bson:"disabled_message_sources,omitempty"`
}

func (p ChatPresentationPatch) ValidFor(provider ChatProvider) bool {
	if provider != ChatTelegram && provider != ChatMattermost {
		return false
	}
	if p.ThinkingDetails != nil && provider != ChatTelegram {
		return false
	}
	if p.DisabledMessageSources != nil && *p.DisabledMessageSources & ^allChatMessageSources != 0 {
		return false
	}
	switch p.AuthorDisplay {
	case "":
		return p.ThinkingDetails != nil || p.DisabledMessageSources != nil
	case ChatAuthorAutomatic:
		return provider == ChatMattermost
	default:
		return p.AuthorDisplay == ChatAuthorLine || p.AuthorDisplay == ChatAuthorBot
	}
}

func (p ChatPresentationPatch) Effective(provider ChatProvider) ChatPresentation {
	mode := p.AuthorDisplay
	if mode == "" {
		mode = ChatAuthorLine
		if provider == ChatMattermost {
			mode = ChatAuthorAutomatic
		}
	}
	var filter ChatMessageFilter
	if p.DisabledMessageSources != nil {
		filter = *p.DisabledMessageSources
	}
	return ChatPresentation{
		DisabledMessageSources: filter,
		ThinkingDetails:        p.ThinkingDetails == nil || *p.ThinkingDetails,
		AuthorDisplay:          mode,
	}
}

type ChatPresentationStore interface {
	LoadChatPresentation(context.Context, string, ChatProvider) (ChatPresentation, error)
	SaveChatPresentation(context.Context, string, ChatProvider, ChatPresentationPatch) (ChatPresentation, error)
}

// ChatMessageFilter contains only optional sources. Zero shows all output.
type ChatMessageFilter uint32

// These bit values are persisted in MongoDB and must never be renumbered.
const (
	ChatMessagePeer          ChatMessageFilter = 1 << 0
	ChatMessageTools         ChatMessageFilter = 1 << 1
	ChatMessageBetweenAgents ChatMessageFilter = 1 << 2
	ChatMessageSystem        ChatMessageFilter = 1 << 3

	allChatMessageSources = ChatMessagePeer | ChatMessageTools | ChatMessageBetweenAgents | ChatMessageSystem
)

var chatMessageNames = []struct {
	name string
	bit  ChatMessageFilter
}{
	{"peer", ChatMessagePeer},
	{"tools", ChatMessageTools},
	{"peers", ChatMessageBetweenAgents},
	{"system", ChatMessageSystem},
}

func (f ChatMessageFilter) MarshalJSON() ([]byte, error) {
	names := make([]string, 0, len(chatMessageNames))
	for _, source := range chatMessageNames {
		if f&source.bit != 0 {
			names = append(names, source.name)
		}
	}
	return json.Marshal(names)
}

func (f *ChatMessageFilter) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err != nil || names == nil {
		return ErrInvalidChatPresentation
	}
	var disabled ChatMessageFilter
	for _, name := range names {
		var bit ChatMessageFilter
		for _, source := range chatMessageNames {
			if source.name == name {
				bit = source.bit
				break
			}
		}
		if bit == 0 || disabled&bit != 0 {
			return ErrInvalidChatPresentation
		}
		disabled |= bit
	}
	*f = disabled
	return nil
}
