package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
)

// Mattermost is the Mattermost bot as a device shows it: no token, no id of the
// bot or of the linked owner, no binding code.
type Mattermost struct {
	Configured            bool                          `json:"configured"`
	OwnerLinked           bool                          `json:"owner_linked"`
	ServerURL             string                        `json:"server_url"`
	PublicURL             string                        `json:"public_url"`
	BotUsername           string                        `json:"bot_username"`
	TokenLastUsedAt       *time.Time                    `json:"token_last_used_at,omitempty"`
	ChannelHeaderMode     credentials.ChannelHeaderMode `json:"channel_header_mode"`
	AgentIdentityOverride mattermost.IdentitySupport    `json:"agent_identity_override"`
	Presentation          *ChatPresentation             `json:"presentation,omitempty"`
}

// Telegram is the Telegram bot under the same rule. ReasonCode says why it
// stopped receiving updates.
type Telegram struct {
	Configured               bool                          `json:"configured"`
	OwnerLinked              bool                          `json:"owner_linked"`
	BotUsername              string                        `json:"bot_username"`
	Polling                  bool                          `json:"polling"`
	ReasonCode               telegram.PollReason           `json:"reason_code,omitempty"`
	PrivacyOff               bool                          `json:"privacy_off"`
	StatusCardMode           credentials.ChannelHeaderMode `json:"status_card_mode"`
	StatusCardPinUnavailable bool                          `json:"status_card_pin_unavailable"`
	TokenLastUsedAt          *time.Time                    `json:"token_last_used_at,omitempty"`
	Presentation             *ChatPresentation             `json:"presentation,omitempty"`
}

// ChatPresentation has ThinkingDetails for Telegram alone.
type ChatPresentation struct {
	AuthorDisplay          installation.ChatAuthorDisplay `json:"author_display"`
	ThinkingDetails        *bool                          `json:"thinking_details,omitempty"`
	DisabledMessageSources installation.ChatMessageFilter `json:"disabled_message_sources"`
}

func FromMattermost(s mattermost.Settings) Mattermost {
	return Mattermost{Configured: s.BotID != "", OwnerLinked: s.BoundUserID != "", ServerURL: s.ServerURL, PublicURL: s.PublicURL,
		BotUsername: s.BotUsername, TokenLastUsedAt: s.TokenLastUsedAt, ChannelHeaderMode: s.ChannelHeaderMode,
		AgentIdentityOverride: s.AgentIdentityOverride, Presentation: presentationOf(installation.ChatMattermost, s.Presentation)}
}

func FromTelegram(s telegram.Settings) Telegram {
	return Telegram{Configured: s.BotID != "", OwnerLinked: s.BoundUserID != "", BotUsername: s.BotUsername, Polling: s.Polling,
		ReasonCode: s.PollReason, PrivacyOff: s.PrivacyOff, StatusCardMode: s.StatusCardMode, StatusCardPinUnavailable: s.StatusCardPinUnavailable,
		TokenLastUsedAt: s.TokenLastUsedAt, Presentation: presentationOf(installation.ChatTelegram, s.Presentation)}
}

func presentationOf(provider installation.ChatProvider, prefs *installation.ChatPresentation) *ChatPresentation {
	if prefs == nil {
		return nil
	}
	view := FromChatPresentation(provider, *prefs)
	return &view
}

func FromChatPresentation(provider installation.ChatProvider, prefs installation.ChatPresentation) ChatPresentation {
	view := ChatPresentation{AuthorDisplay: prefs.AuthorDisplay, DisabledMessageSources: prefs.DisabledMessageSources}
	if provider == installation.ChatTelegram {
		view.ThinkingDetails = &prefs.ThinkingDetails
	}
	return view
}
