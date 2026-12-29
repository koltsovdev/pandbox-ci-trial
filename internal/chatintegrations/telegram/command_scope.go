package telegram

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type botCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func telegramRoomCommands(paired bool) []botCommand {
	commands := []botCommand{
		{"status", "Show the room status"},
		{"model", "Choose Primary model and effort"},
		{"messenger", "View or change Messenger"},
		{"cancel", "Cancel the Primary turn"},
		{"close", "Close the room"},
		{"connect", "Switch to a running sandbox, by name or from a list"},
		{"disconnect", "Disconnect this chat"},
		{"recap", "View or change Recap"},
		{"new", "Set up a room"},
	}
	if paired {
		commands = append(commands, botCommand{"peer", "Send a message to Peer"}, botCommand{"cancel_peer", "Cancel the Peer turn"}, botCommand{"model_peer", "Choose Peer model and effort"})
	}
	return commands
}

var unlinkedOwnerCommands = []botCommand{{"new", "Set up a room"}, {"connect", "Connect to a running sandbox, by name or from a list"}}

type botCommandScope struct {
	Type   string `json:"type"`
	ChatID int64  `json:"chat_id,omitempty"`
	UserID int64  `json:"user_id,omitempty"`
}

func ownerCommandScope(chatID, owner int64) (botCommandScope, bool) {
	if owner <= 0 {
		return botCommandScope{}, false
	}
	switch {
	case chatID == owner:
		return botCommandScope{Type: "chat", ChatID: chatID}, true
	case chatID < 0:
		return botCommandScope{Type: "chat_member", ChatID: chatID, UserID: owner}, true
	default:
		return botCommandScope{}, false
	}
}

func (c client) configureCommands(ctx context.Context, chatID, owner int64, commands []botCommand) {
	scope, ok := ownerCommandScope(chatID, owner)
	if !ok {
		return
	}
	c.configureCommandScope(ctx, scope, commands)
}

func (c client) configureCommandScope(ctx context.Context, scope botCommandScope, commands []botCommand) {
	if len(commands) == 0 {
		_ = c.presenceAction(ctx, "deleteMyCommands", struct {
			Scope botCommandScope `json:"scope"`
		}{scope})
		return
	}
	_ = c.presenceAction(ctx, "setMyCommands", struct {
		Scope    botCommandScope `json:"scope"`
		Commands []botCommand    `json:"commands"`
	}{scope, commands})
}

// A group gets the bot's generic commands unless the owner's linked
// chat-member scope overrides them. Unlink then needs only to delete that
// override, and unbinding can clear the fallback without a list of old chats.
func (c client) configureUnlinkedGroups(ctx context.Context, commands []botCommand) {
	c.configureCommandScope(ctx, botCommandScope{Type: "all_group_chats"}, commands)
}

func (w *worker) installLinkCommands(ctx context.Context, link Link, paired bool) {
	w.client.configureCommands(ctx, link.ChatID, w.bound.Load(), telegramRoomCommands(paired))
}

func (w *worker) clearLinkCommands(ctx context.Context, chatID int64) {
	owner := w.bound.Load()
	w.client.configureCommands(ctx, chatID, owner, nil)
	if chatID == owner {
		w.client.configureCommands(ctx, chatID, owner, unlinkedOwnerCommands)
	}
}

func (w *worker) installBoundCommands() {
	owner := w.bound.Load()
	if owner <= 0 || w.ctx.Err() != nil || w.service.deps.Links == nil {
		return
	}
	ctx, stop := context.WithTimeout(w.ctx, roomActionTimeout)
	defer stop()
	w.installUnlinkedGroupCommands(ctx, owner)
	links, _ := w.service.deps.Links.TelegramLinks(ctx, w.owner, w.config.BotID)
	private := false
	for _, link := range links {
		r := w.room(link.ChatID)
		r.mu.Lock()
		current, err := w.link(ctx, r)
		if err == nil && current == link && w.access(ctx, r.id, owner) == nil {
			conversation, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
			if err == nil && conversation.ID == link.ConversationID {
				w.installLinkCommands(ctx, link, conversation.Paired())
				private = private || link.ChatID == owner
			}
		}
		r.mu.Unlock()
	}
	if !private && ctx.Err() == nil {
		r := w.room(owner)
		r.mu.Lock()
		if current, err := w.link(ctx, r); err == nil && current == (Link{}) {
			w.client.configureCommands(ctx, owner, owner, unlinkedOwnerCommands)
		}
		r.mu.Unlock()
	}
}

func (w *worker) installUnlinkedGroupCommands(ctx context.Context, owner int64) {
	s := w.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker == w && w.ctx.Err() == nil && w.bound.Load() == owner {
		w.client.configureUnlinkedGroups(ctx, unlinkedOwnerCommands)
	}
}

func (s *Service) clearBoundCommands(ctx context.Context, owner string, config credentials.TelegramConfig) {
	if config.BoundUserID <= 0 || config.BotID <= 0 || config.BotToken == "" {
		return
	}
	ctx, stop := context.WithTimeout(ctx, requestTimeout)
	defer stop()
	api := s.newClient(config.BotToken)
	api.configureUnlinkedGroups(ctx, nil)
	api.configureCommands(ctx, config.BoundUserID, config.BoundUserID, nil)
	if s.deps.Links == nil {
		return
	}
	links, err := s.deps.Links.TelegramLinks(ctx, owner, config.BotID)
	if err != nil {
		return
	}
	for _, link := range links {
		if link.ChatID < 0 && link.BotID == config.BotID && link.OwnerID == owner {
			api.configureCommands(ctx, link.ChatID, config.BoundUserID, nil)
		}
	}
}
