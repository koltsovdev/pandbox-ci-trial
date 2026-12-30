package mattermost

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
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

func (w *worker) prepareConnect(ctx context.Context, r *room, user, name string, explicit bool) (chatintegrations.OpenConnect, error) {
	var postLimit int
	view := chatintegrations.ConnectPresentation{
		PageSize: connectPageSize, Describe: connectDescription, FormatRow: connectListRow,
		Connections: w.service.deps.Connections, Owner: w.owner,
		Endpoint: func(link chatintegrations.ChatLink) chatintegrations.ChatDetach {
			return w.connectEndpoint(r, user, link)
		},
		ReadLink: func(ctx context.Context) (chatintegrations.ChatLink, error) { return w.connectLink(ctx, r, user) },
		Reset:    func(link chatintegrations.ChatLink) { r.beginCommand("", link.Generation) },
		Render: func(ctx context.Context, _ chatintegrations.ChatLink, screen chatintegrations.ConnectScreen) {
			w.renderConnect(ctx, r, screen, postLimit)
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
	open := view.OpenCurrent
	if name != "" {
		var err error
		open, err = view.ByName(ctx, name, explicit)
		if err != nil || open == nil {
			return nil, err
		}
	}
	return func(ctx context.Context, current chatintegrations.ChatLink) {
		config, err := w.client.clientConfig(ctx)
		if err != nil {
			w.say(ctx, r.id, "Pandbox could not read the message size limit. Send connect to retry.")
			return
		}
		postLimit = config.postLimit
		open(ctx, current)
	}, nil
}

func (w *worker) renderConnect(ctx context.Context, r *room, screen chatintegrations.ConnectScreen, postLimit int) {
	// Never truncate a confirmation while still offering Continue.
	if utf8.RuneCountInString(screen.Text) > postLimit {
		w.say(ctx, r.id, cutCardText("The connect menu exceeds this server’s post limit.", postLimit))
		return
	}
	if len(screen.Rows) == 0 && len(screen.Actions) == 0 {
		w.say(ctx, r.id, screen.Text)
		return
	}
	var group controlGroup
	if len(screen.Rows) > 0 {
		group.title = "Running sandboxes"
		lines := make([]string, 0, len(screen.Rows))
		for _, row := range screen.Rows {
			lines = append(lines, row.Text)
			if row.Action.Run != nil {
				group.choices = append(group.choices, connectChoice(row.Action))
			}
		}
		group.text = strings.Join(lines, "\n")
	}
	for _, action := range screen.Actions {
		if len(screen.Rows) > 0 {
			action.Label = strings.TrimSuffix(action.Label, " page")
		}
		group.choices = append(group.choices, connectChoice(action))
	}
	w.publishControls(ctx, r, screen.Text, true, group)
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
		// watchClose may still owe the final edit after CloseDeleted was saved.
		Closing:    r.commandGeneration == expected.Generation && r.closeOperation != "" && r.interaction != nil,
		Checkpoint: roomCheckpoints{store: w.service.deps.Links, link: Link{w.server, r.id, expected.ConversationID}}.LoadCheckpoint,
		Check: func(ctx context.Context) error {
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
// the room's posts as they are.
func (w *worker) silentEndpoint(r *room, user string, expected chatintegrations.ChatLink) chatintegrations.ChatDetach {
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
	endpoint := w.silentEndpoint(r, w.boundUser(), expected)
	if state, err := connections.CurrentRoom(ctx, w.owner, expected, endpoint); err == nil && state.CanRetire {
		_ = connections.Disconnect(ctx, w.owner, expected, endpoint)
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

func (w *worker) detachChat(ctx context.Context, r *room, user string, expected chatintegrations.ChatLink, silent bool) error {
	link := Link{w.server, r.id, expected.ConversationID}
	sessionID, err := w.service.deps.Connections.ConfirmOriginRetired(ctx, w.owner, link.ConversationID)
	if err != nil {
		return err
	}
	if err := w.retireCompetingCreations(ctx, r, link); err != nil {
		return err
	}
	hadReader := r.output.Reader != nil
	r.output.Stop()
	w.clearLinkPresence(ctx, r, link, expected.Generation)
	err = w.connectEndpoint(r, user, expected).Check(ctx)
	if err == nil {
		deleted := w.service.deps.Links.DeleteMattermostLink(ctx, link, expected.Generation)
		err = chatintegrations.ConfirmChatDelete(ctx, deleted, func(ctx context.Context) bool {
			_, err := w.link(ctx, r)
			return errors.Is(err, ErrNoLink)
		})
	}
	if err != nil {
		if hadReader {
			// A failed check or delete may leave a live chat. Re-read
			// the link after releasing the room lock before resuming.
			w.launch(func() { w.resumeLinkedRoom(r.id) })
		}
		return err
	}
	if !silent && r.postID != "" {
		clear, cancel := context.WithTimeout(ctx, chatintegrations.ChatCleanupTimeout)
		_ = w.client.editPost(clear, r.postID, "Chat disconnected.", map[string]any{"attachments": []attachment{}})
		cancel()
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

// The input position is settled before this command. Continue through the
// same history only after a confirmed refusal on the original generation.
func (w *worker) disconnectChat(ctx context.Context, r *room, target commandTarget) error {
	expected := w.chatAddress(r)
	expected.ConversationID, expected.Generation = target.link.ConversationID, target.generation
	user := target.post.UserID
	endpoint := w.connectEndpoint(r, user, expected)
	err := w.service.deps.Connections.Disconnect(ctx, w.owner, expected, endpoint)
	// A lost delete acknowledgement can exhaust the command's deadline.
	reply, cancel := context.WithTimeout(w.ctx, chatintegrations.ChatCleanupTimeout)
	defer cancel()
	if allowed, _ := w.roomMembership(reply, r.id, user); !allowed {
		return errRoomAccessDenied
	}
	if err == nil {
		w.say(reply, r.id, chatintegrations.ChatDisconnected)
		return delivery.ErrLinkChanged
	}
	generation, readErr := w.roomGeneration(reply, r, target.link)
	if errors.Is(readErr, delivery.ErrLinkChanged) || errors.Is(readErr, ErrNoLink) || readErr == nil && generation != target.generation {
		return delivery.ErrLinkChanged
	}
	if readErr != nil {
		w.say(reply, r.id, "Pandbox could not confirm disconnection. Send `connect` to check this chat.")
		return readErr
	}
	if errors.Is(err, chatintegrations.ErrLinkFinishing) {
		w.say(reply, r.id, chatintegrations.ConnectFailure(err))
	} else {
		w.say(reply, r.id, "This chat is still connected. Send `disconnect` again to retry.")
	}
	return nil
}
