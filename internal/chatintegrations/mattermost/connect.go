package mattermost

import (
	"context"
	"errors"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (w *worker) chatAddress(r *room) chatintegrations.ChatLink {
	return chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: w.server, ChatID: r.id}
}

func (w *worker) connectLink(ctx context.Context, r *room, user string) (chatintegrations.ChatLink, error) {
	if allowed, _ := w.roomMembership(ctx, r.id, user); !allowed {
		return chatintegrations.ChatLink{}, errRoomAccessDenied
	}
	link, err := w.link(ctx, r)
	if errors.Is(err, ErrNoLink) {
		return chatintegrations.ChatLink{}, nil
	}
	if err != nil {
		return chatintegrations.ChatLink{}, err
	}
	generation, err := w.roomGeneration(ctx, r, link)
	result := w.chatAddress(r)
	result.ConversationID, result.Generation = link.ConversationID, generation
	return result, err
}

func (w *worker) openConnect(ctx context.Context, r *room, user string) {
	view := chatintegrations.ConnectPresentation{
		Connections: w.service.deps.Connections, Owner: w.owner,
		ReadLink: func(ctx context.Context) (chatintegrations.ChatLink, error) { return w.connectLink(ctx, r, user) },
		Reset:    func(link chatintegrations.ChatLink) { r.beginCommand("", link.Generation) },
		Render: func(ctx context.Context, _ chatintegrations.ChatLink, screen chatintegrations.ConnectScreen) {
			w.renderConnect(ctx, r, screen)
		},
		Notice: func(ctx context.Context, text string) {
			if allowed, _ := w.roomMembership(ctx, r.id, user); allowed {
				w.say(ctx, r.id, text)
			}
		},
		Apply: func(ctx context.Context, link chatintegrations.ChatLink, target chatintegrations.ConnectRoom) error {
			return w.applyConnect(ctx, r, user, link, target)
		},
	}
	view.Open(ctx)
}

func (w *worker) renderConnect(ctx context.Context, r *room, screen chatintegrations.ConnectScreen) {
	var groups []controlGroup
	for _, row := range screen.Rows {
		group := controlGroup{text: strings.ReplaceAll(row.Text, "\n", "  \n")}
		if row.Action.Run != nil {
			group.choices = append(group.choices, connectChoice(row.Action))
		}
		groups = append(groups, group)
	}
	if len(screen.Actions) != 0 {
		group := controlGroup{}
		for _, action := range screen.Actions {
			group.choices = append(group.choices, connectChoice(action))
		}
		groups = append(groups, group)
	}
	if len(groups) == 0 {
		w.say(ctx, r.id, screen.Text)
		return
	}
	w.publishControls(ctx, r, screen.Text, true, groups...)
}

func connectChoice(action chatintegrations.ConnectAction) choice {
	return choice{action.Label, func(ctx context.Context, _ string) { action.Run(ctx) }}
}

func (w *worker) applyConnect(ctx context.Context, r *room, user string, current chatintegrations.ChatLink, target chatintegrations.ConnectRoom) error {
	var position InputPosition
	var generation string
	created, err := w.service.deps.Connections.Switch(ctx, chatintegrations.ConnectRequest{
		Owner: w.owner, Address: w.chatAddress(r), Current: current, Target: target,
		Receive: w.connectEndpoint(r, user, current),
		Prepare: func(ctx context.Context) error {
			if err := w.connectEndpoint(r, user, chatintegrations.ChatLink{}).Check(ctx); err != nil {
				return err
			}
			var err error
			position, err = w.newestInputPosition(ctx, r.id)
			return err
		},
		Insert: func(ctx context.Context, room conversation.Conversation) (string, error) {
			if !w.authorized(user) {
				return "", errRoomAccessDenied
			}
			var err error
			generation, err = w.service.deps.Links.InsertMattermostConnectedLink(ctx, Link{w.server, r.id, room.ID}, room.EventSeq, position)
			return generation, err
		},
	})
	if err != nil {
		return err
	}
	confirmed := w.chatAddress(r)
	confirmed.ConversationID, confirmed.Generation = created.ID, generation
	w.presentConnectedRoom(r, user, confirmed, created.Snapshot(), target.Name)
	return nil
}

func (w *worker) presentConnectedRoom(r *room, user string, confirmed chatintegrations.ChatLink, created conversation.Snapshot, name string) {
	ctx, cancel := context.WithTimeout(w.ctx, chatintegrations.ChatConnectStartupTimeout)
	defer cancel()
	if w.connectEndpoint(r, user, confirmed).Check(ctx) != nil {
		return
	}
	link := Link{w.server, r.id, created.ID}
	if r.postID != "" {
		_ = w.client.editPost(ctx, r.postID, chatintegrations.ConnectedTo(name), map[string]any{"attachments": []attachment{}})
	} else {
		w.say(ctx, r.id, chatintegrations.ConnectedTo(name))
	}
	r.clearControls()
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(w.owner, created.SessionID)
	}
	w.wakeInput(r, link)
	_ = w.resumeRoom(ctx, r, link, created)
}

func (w *worker) connectEndpoint(r *room, user string, expected chatintegrations.ChatLink) chatintegrations.ChatDetach {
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
	w, user := s.boundChatWorker(owner)
	if w == nil || link.Provider != chatintegrations.IntegrationMattermost || link.Instance != w.server || link.ChatID == "" {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectOldChat
	}
	r := w.room(link.ChatID)
	if !r.mu.TryLock() {
		return chatintegrations.ChatDetach{}, nil, chatintegrations.ErrConnectBusy
	}
	endpoint := w.connectEndpoint(r, user, link)
	if err := endpoint.Check(ctx); err != nil {
		r.mu.Unlock()
		return chatintegrations.ChatDetach{}, nil, errors.Join(chatintegrations.ErrConnectOldChat, err)
	}
	endpoint.Notice = func(ctx context.Context) {
		if allowed, _ := w.roomMembership(ctx, r.id, user); allowed {
			w.say(ctx, r.id, chatintegrations.ChatTakenOver)
		}
	}
	return endpoint, r.mu.Unlock, nil
}

func (w *worker) detachChat(ctx context.Context, r *room, user string, expected chatintegrations.ChatLink) error {
	link := Link{w.server, r.id, expected.ConversationID}
	sessionID, err := w.service.deps.Connections.ConfirmOriginRetired(ctx, w.owner, link.ConversationID)
	if err != nil {
		return err
	}
	if err := w.retireCompetingCreations(ctx, r, link); err != nil {
		return err
	}
	r.output.Stop()
	w.clearLinkPresence(ctx, r, link, expected.Generation)
	if err := w.connectEndpoint(r, user, expected).Check(ctx); err != nil {
		return err
	}
	if r.postID != "" {
		clear, cancel := context.WithTimeout(ctx, chatintegrations.ChatCleanupTimeout)
		_ = w.client.editPost(clear, r.postID, "Chat disconnected.", map[string]any{"attachments": []attachment{}})
		cancel()
	}
	deleted := w.service.deps.Links.DeleteMattermostLink(ctx, link, expected.Generation)
	if err := chatintegrations.ConfirmChatDelete(ctx, deleted, func(ctx context.Context) bool {
		_, err := w.link(ctx, r)
		return errors.Is(err, ErrNoLink)
	}); err != nil {
		return err
	}
	r.clearControls()
	r.writtenHeader.Store(nil)
	w.clearOutputRecovery(r)
	w.service.partnerPosts.Delete(link)
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(w.owner, sessionID)
	}
	return nil
}

func (w *worker) disconnectChat(ctx context.Context, r *room, target commandTarget) error {
	expected := w.chatAddress(r)
	expected.ConversationID, expected.Generation = target.link.ConversationID, target.generation
	endpoint := w.connectEndpoint(r, target.post.UserID, expected)
	if err := w.service.deps.Connections.Disconnect(ctx, w.owner, expected, endpoint); err != nil {
		if endpoint.Check(ctx) == nil {
			w.say(ctx, r.id, "Pandbox could not confirm disconnection. Send disconnect to try again.")
		}
		return err
	}
	if allowed, _ := w.roomMembership(ctx, r.id, target.post.UserID); allowed {
		w.say(ctx, r.id, chatintegrations.ChatDisconnected)
	}
	return nil
}
