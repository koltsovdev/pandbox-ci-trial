package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/terminal"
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
	w.connectPresentation(r, user).Open(ctx)
}

func (w *worker) namedConnect(ctx context.Context, r *room, link Link, m message, command roomCommand) (bool, error) {
	if w.service.deps.Connections == nil {
		return command.explicit, nil
	}
	view := w.connectPresentation(r, m.From.ID)
	current, err := view.ReadLink(ctx)
	if err != nil {
		w.holdForAccess(ctx, r, link, err)
		return false, err
	}
	if w.linkedChat(r, current).link != link {
		return false, delivery.ErrLinkChanged
	}
	// The poller may replay a previously handled command after a disconnect.
	// Only a bare name in a linked chat still needs a lookup to classify it.
	explicit := command.explicit || link == (Link{})
	replayed := m.Date <= w.startedAt.Unix()
	if !replayed || !explicit {
		open, err := view.ByName(ctx, command.sandbox, explicit)
		if err != nil || open == nil {
			return false, err
		}
		if !replayed {
			open(ctx, current)
			return true, nil
		}
	}
	view.OpenCurrent(ctx, current)
	return true, nil
}

func (w *worker) connectPresentation(r *room, user int64) chatintegrations.ConnectPresentation {
	return chatintegrations.ConnectPresentation{
		Connections: w.service.deps.Connections, Owner: w.owner,
		Endpoint: func(link chatintegrations.ChatLink) chatintegrations.ChatDetach {
			return w.connectEndpoint(r, user, link)
		},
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
	target := w.linkedChat(r, expected)
	return chatintegrations.ChatDetach{
		Closing: r.closing.target == target && (r.closing.state.Pending() || r.closing.state == terminal.CloseQuestion),
		Checkpoint: func(ctx context.Context) (delivery.Checkpoint, error) {
			return w.service.deps.Links.TelegramCheckpoint(ctx, target.link)
		}, Check: func(ctx context.Context) error {
			return chatintegrations.VerifyChatLink(ctx, expected, func(ctx context.Context) (chatintegrations.ChatLink, error) {
				return w.connectLink(ctx, r, user)
			})
		},
		Unlink: func(ctx context.Context) error {
			return w.detachChat(ctx, r, user, expected, false)
		},
	}
}

// silentEndpoint detaches only after a confirmed sandbox close and leaves
// the room's messages as they are.
func (w *worker) silentEndpoint(r *room, user int64, expected chatintegrations.ChatLink) chatintegrations.ChatDetach {
	endpoint := w.connectEndpoint(r, user, expected)
	endpoint.Silent = true
	endpoint.Unlink = func(ctx context.Context) error { return w.detachChat(ctx, r, user, expected, true) }
	return endpoint
}

// retireFinishedRoom removes the link of a closed sandbox once its reader has
// delivered everything. The caller holds room.mu. Anything unconfirmed keeps
// the link, and the next discovery pass checks it again.
func (w *worker) retireFinishedRoom(ctx context.Context, r *room, link Link) {
	connections, reader := w.service.deps.Connections, r.output.Reader
	if connections == nil || reader == nil || !reader.Drained() {
		return
	}
	expected := w.chatAddress(r)
	expected.ConversationID, expected.Generation = link.ConversationID, reader.Generation
	endpoint := w.silentEndpoint(r, w.bound.Load(), expected)
	if state, err := connections.CurrentRoom(ctx, w.owner, expected, endpoint); err == nil && state.CanRetire {
		_ = connections.Disconnect(ctx, w.owner, expected, endpoint)
	}
}

// replaceFinishedRoom lets New leave a closed sandbox and open the wizard.
// It reports false when the room still needs the ordinary refusal.
func (w *worker) replaceFinishedRoom(ctx context.Context, r *room, link Link, m message) bool {
	connections := w.service.deps.Connections
	if connections == nil {
		return false
	}
	cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil || cp.Generation == "" {
		return false
	}
	user, expected := m.From.ID, w.chatAddress(r)
	expected.ConversationID, expected.Generation = link.ConversationID, cp.Generation
	endpoint := w.silentEndpoint(r, user, expected)
	state, err := connections.CurrentRoom(ctx, w.owner, expected, endpoint)
	if err != nil {
		return false
	}
	if state.State == chatintegrations.LinkFinishing {
		w.say(ctx, r, chatintegrations.ConnectFailure(chatintegrations.ErrLinkFinishing))
		return true
	}
	if !state.CanRetire {
		return false
	}
	if !afterRoomLink(m.Date, cp) {
		return true // a retained update from before this link
	}
	if err := connections.Disconnect(ctx, w.owner, expected, endpoint); err != nil {
		w.refuseDisconnect(ctx, r, endpoint, err, "/new")
		return true
	}
	// Readback may have confirmed deletion after the original deadline.
	next, cancel := context.WithTimeout(w.ctx, roomActionTimeout)
	defer cancel()
	if w.connectEndpoint(r, user, chatintegrations.ChatLink{}).Check(next) == nil {
		w.openWizard(next, r)
	}
	return true
}

func (w *worker) refuseDisconnect(ctx context.Context, r *room, endpoint chatintegrations.ChatDetach, err error, command string) {
	if endpoint.Check(ctx) != nil {
		return
	}
	text := "Pandbox could not confirm disconnection. Send " + command + " to try again."
	if errors.Is(err, chatintegrations.ErrLinkFinishing) {
		text = chatintegrations.ConnectFailure(err)
	}
	w.say(ctx, r, text)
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

func (w *worker) detachChat(ctx context.Context, r *room, user int64, expected chatintegrations.ChatLink, silent bool) error {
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
		if !silent && card.id != 0 {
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
		w.refuseDisconnect(ctx, r, endpoint, err, "/disconnect")
		return
	}
	if w.access(ctx, r.id, user) == nil {
		w.say(ctx, r, chatintegrations.ChatDisconnected)
	}
}
