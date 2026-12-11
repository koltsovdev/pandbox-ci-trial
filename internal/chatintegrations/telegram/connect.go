package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (w *worker) chatAddress(r *room) chatintegrations.ChatLink {
	return chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: idString(w.config.BotID), ChatID: idString(r.id)}
}

func (w *worker) connectLink(ctx context.Context, r *room, user int64) (chatintegrations.ChatLink, error) {
	if err := w.access(ctx, r.id, user); err != nil {
		return chatintegrations.ChatLink{}, err
	}
	link, err := w.link(ctx, r)
	if err != nil || link == (Link{}) {
		return chatintegrations.ChatLink{}, err
	}
	cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err == nil && cp.Generation == "" {
		err = chatintegrations.ErrConnectRoomChanged
	}
	result := w.chatAddress(r)
	result.ConversationID, result.Generation = link.ConversationID, cp.Generation
	return result, err
}

func (w *worker) linkedChat(r *room, link chatintegrations.ChatLink) linkedRoom {
	if link == (chatintegrations.ChatLink{}) {
		return linkedRoom{}
	}
	return linkedRoom{Link{w.owner, w.config.BotID, r.id, link.ConversationID}, link.Generation}
}

func (w *worker) openConnect(ctx context.Context, r *room, user int64) {
	view := chatintegrations.ConnectPresentation{
		Connections: w.service.deps.Connections, Owner: w.owner,
		ReadLink: func(ctx context.Context) (chatintegrations.ChatLink, error) { return w.connectLink(ctx, r, user) },
		Reset: func(link chatintegrations.ChatLink) {
			r.stopWizardObserver()
			r.menu, r.wizard, r.wizardCard = nil, nil, nil
			r.form = controlView{target: w.linkedChat(r, link)}
		},
		Render: func(ctx context.Context, link chatintegrations.ChatLink, screen chatintegrations.ConnectScreen) {
			w.renderConnect(ctx, r, w.linkedChat(r, link), screen)
		},
		Notice: func(ctx context.Context, text string) {
			if w.access(ctx, r.id, user) == nil {
				w.say(ctx, r, text)
			}
		},
		Apply: func(ctx context.Context, link chatintegrations.ChatLink, target chatintegrations.ConnectRoom) error {
			return w.applyConnect(ctx, r, user, link, target)
		},
	}
	view.Open(ctx)
}

func (w *worker) renderConnect(ctx context.Context, r *room, link linkedRoom, screen chatintegrations.ConnectScreen) {
	lines := []string{screen.Text}
	var choices []choice
	for _, row := range screen.Rows {
		lines = append(lines, row.Text)
		if row.Action.Run != nil {
			choices = append(choices, connectChoice(row.Action))
		}
	}
	for _, action := range screen.Actions {
		choices = append(choices, connectChoice(action))
	}
	w.showControl(ctx, r, &r.form, link, strings.Join(lines, "\n\n"), choices...)
}

func connectChoice(action chatintegrations.ConnectAction) choice {
	return choice{action.Label, func(ctx context.Context, _ string) { action.Run(ctx) }}
}

func (w *worker) applyConnect(ctx context.Context, r *room, user int64, current chatintegrations.ChatLink, target chatintegrations.ConnectRoom) error {
	var generation string
	created, err := w.service.deps.Connections.Switch(ctx, chatintegrations.ConnectRequest{
		Owner: w.owner, Address: w.chatAddress(r), Current: current, Target: target,
		Receive: w.connectEndpoint(r, user, current),
		Prepare: w.connectEndpoint(r, user, chatintegrations.ChatLink{}).Check,
		Insert: func(ctx context.Context, room conversation.Conversation) (string, error) {
			if w.bound.Load() != user || w.ctx.Err() != nil {
				return "", errAccessDenied
			}
			var err error
			generation, err = w.service.deps.Links.InsertTelegramConnectedLink(ctx, Link{w.owner, w.config.BotID, r.id, room.ID}, room.EventSeq)
			return generation, err
		},
	})
	if err != nil {
		return err
	}
	confirmed := w.chatAddress(r)
	confirmed.ConversationID, confirmed.Generation = created.ID, generation
	w.presentConnectedRoom(r, user, confirmed, created, target.Name)
	return nil
}

func (w *worker) presentConnectedRoom(r *room, user int64, confirmed chatintegrations.ChatLink, created conversation.Conversation, name string) {
	ctx, cancel := context.WithTimeout(w.ctx, chatintegrations.ChatConnectStartupTimeout)
	defer cancel()
	defer func() { r.form = controlView{} }()
	if w.connectEndpoint(r, user, confirmed).Check(ctx) != nil {
		return
	}
	target := w.linkedChat(r, confirmed)
	if w.startLinkedRoom(ctx, r, target.link, target.generation, created) {
		w.showControl(ctx, r, &r.form, target, chatintegrations.ConnectedTo(name))
		w.installLinkCommands(ctx, target.link, created.Paired())
	}
}

func (w *worker) connectEndpoint(r *room, user int64, expected chatintegrations.ChatLink) chatintegrations.ChatDetach {
	return chatintegrations.ChatDetach{
		Check: func(ctx context.Context) error {
			return chatintegrations.VerifyChatLink(ctx, expected, func(ctx context.Context) (chatintegrations.ChatLink, error) {
				return w.connectLink(ctx, r, user)
			})
		},
		Unlink: func(ctx context.Context) error {
			return w.detachChat(ctx, r, user, expected)
		},
	}
}

func (s *Service) ReserveChatDetach(ctx context.Context, owner string, link chatintegrations.ChatLink) (chatintegrations.ChatDetach, func(), error) {
	s.mu.Lock()
	w := s.worker
	s.mu.Unlock()
	chatID, err := strconv.ParseInt(link.ChatID, 10, 64)
	if err != nil || chatID == 0 || w == nil || w.ctx.Err() != nil || w.owner != owner ||
		link.Provider != chatintegrations.IntegrationTelegram || link.Instance != idString(w.config.BotID) {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectOldChat
	}
	r := w.room(chatID)
	if !r.mu.TryLock() {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectBusy
	}
	user := w.bound.Load()
	endpoint := w.connectEndpoint(r, user, link)
	if err := endpoint.Check(ctx); err != nil {
		r.mu.Unlock()
		return chatintegrations.ChatDetach{}, nil, errors.Join(chatintegrations.ErrConnectOldChat, err)
	}
	endpoint.Notice = func(ctx context.Context) {
		if w.access(ctx, r.id, user) == nil {
			w.say(ctx, r, chatintegrations.ChatTakenOver)
		}
	}
	return endpoint, r.mu.Unlock, nil
}

func (w *worker) detachChat(ctx context.Context, r *room, user int64, expected chatintegrations.ChatLink) error {
	target := w.linkedChat(r, expected)
	sessionID, err := w.service.deps.Connections.ConfirmOriginRetired(ctx, w.owner, expected.ConversationID)
	if err != nil {
		return err
	}
	r.output.Stop()
	r.stopPresence()
	w.unpinClosedStatus(ctx, r, target)
	if err := w.connectEndpoint(r, user, expected).Check(ctx); err != nil {
		return err
	}
	var menuCard wizardCard
	if menu := r.menu; menu != nil && menu.link == target.link && menu.generation == target.generation {
		menuCard.id = menu.messageID
	}
	for _, card := range []*wizardCard{&r.form.card, &r.closing.card, &menuCard} {
		if card.id != 0 {
			clear, cancel := context.WithTimeout(ctx, chatintegrations.ChatCleanupTimeout)
			_ = w.editControlCard(clear, r, card, target.link, target.generation, "Chat disconnected.", &inlineKeyboard{Buttons: [][]inlineButton{}})
			cancel()
		}
	}
	deleted := w.service.deps.Links.DeleteTelegramLink(ctx, target.link, target.generation)
	if err := chatintegrations.ConfirmChatDelete(ctx, deleted, func(ctx context.Context) bool {
		current, err := w.link(ctx, r)
		return err == nil && current == (Link{})
	}); err != nil {
		return err
	}
	r.form, r.closing, r.menu = controlView{}, closeView{}, nil
	r.deliveryDelay.Store(nil)
	w.service.accessEpisodes.Delete(target)
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(w.owner, sessionID)
	}
	w.workspaceChanged()
	scopeCtx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	w.clearLinkCommands(scopeCtx, r.id)
	cancel()
	return nil
}

func (w *worker) disconnectChat(ctx context.Context, r *room, user int64, target linkedRoom) {
	expected := w.chatAddress(r)
	expected.ConversationID, expected.Generation = target.link.ConversationID, target.generation
	endpoint := w.connectEndpoint(r, user, expected)
	if err := w.service.deps.Connections.Disconnect(ctx, w.owner, expected, endpoint); err != nil {
		if endpoint.Check(ctx) == nil {
			w.say(ctx, r, "Pandbox could not confirm disconnection. Send /disconnect to try again.")
		}
		return
	}
	if w.access(ctx, r.id, user) == nil {
		w.say(ctx, r, chatintegrations.ChatDisconnected)
	}
}
