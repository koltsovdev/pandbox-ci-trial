package chatintegrations

import (
	"context"
	"errors"
)

// ErrConversationLinksUnavailable means the adapter cannot confirm its current binding.
var ErrConversationLinksUnavailable = errors.New("verified messenger binding is unavailable")

type ConversationIntegration string

const (
	IntegrationAPI        ConversationIntegration = "api"
	IntegrationNone       ConversationIntegration = "none"
	IntegrationMattermost ConversationIntegration = "mattermost"
	IntegrationTelegram   ConversationIntegration = "telegram"
	IntegrationUnknown    ConversationIntegration = "unknown"
)

type ConversationLinkReader func(context.Context, string) (map[string]bool, error)

type ConversationLinks struct {
	Mattermost  map[string]bool
	Telegram    map[string]bool
	Unavailable bool
}

func ReadConversationLinks(ctx context.Context, ownerID string, mattermost, telegram ConversationLinkReader) ConversationLinks {
	var links ConversationLinks
	var mattermostErr, telegramErr error
	if mattermost != nil {
		links.Mattermost, mattermostErr = mattermost(ctx, ownerID)
	}
	if telegram != nil {
		links.Telegram, telegramErr = telegram(ctx, ownerID)
	}
	links.Unavailable = mattermostErr != nil || telegramErr != nil
	return links
}

func (l ConversationLinks) Integration(id string) ConversationIntegration {
	mattermost, telegram := l.Mattermost[id], l.Telegram[id]
	switch {
	case mattermost && !telegram:
		return IntegrationMattermost
	case telegram && !mattermost:
		return IntegrationTelegram
	case l.Unavailable || (mattermost && telegram):
		return IntegrationUnknown
	default:
		return IntegrationAPI
	}
}
