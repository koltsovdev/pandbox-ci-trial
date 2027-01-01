package httpapi

import (
	"net/http"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

// linkedChat is where else a conversation is visible, as a device reads it.
func linkedChat(links chatintegrations.ConversationLinks, id string) string {
	switch links.Integration(id) {
	case chatintegrations.IntegrationMattermost:
		return mobileview.LinkedChatMattermost
	case chatintegrations.IntegrationTelegram:
		return mobileview.LinkedChatTelegram
	case chatintegrations.IntegrationUnknown:
		return mobileview.LinkedChatUnknown
	}
	return ""
}

// conversationForCaller is a conversation as the caller receives it: the
// mobile view for a device, the snapshot for everyone else.
func (api conversationAPI) conversationForCaller(r *http.Request, ownerID string, c conversation.Conversation) any {
	if _, call := mobileCaller(r); call != mobileCallVerified {
		return c.Snapshot()
	}
	return mobileview.FromConversation(c, api.linkedChat(r, ownerID, c.ID))
}

func (api conversationAPI) linkedChat(r *http.Request, ownerID, id string) string {
	links := chatintegrations.ReadConversationLinks(r.Context(), ownerID, api.mattermostLinks, api.telegramLinks)
	return linkedChat(links, id)
}

// messageForCaller is a message as the caller receives it.
func messageForCaller(r *http.Request, m conversation.Message) any {
	if _, call := mobileCaller(r); call == mobileCallVerified {
		return mobileview.FromMessage(m)
	}
	return messageJSON(m)
}

// operationForCaller is an operation as the caller receives it.
func operationForCaller(r *http.Request, o conversation.Operation) any {
	if _, call := mobileCaller(r); call == mobileCallVerified {
		return mobileview.FromOperation(o)
	}
	return o
}
