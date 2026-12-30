package mattermost

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	roomInboxSize         = 32
	inboundTimeout        = 30 * time.Second
	postAccessUnconfirmed = "Pandbox could not verify access to this channel. Your post was not sent to the agent."
)

func (w *worker) enqueuePost(p post) {
	if p.ID == "" || p.ChannelID == "" {
		return
	}
	w.wakeLinkedOutput(p.ChannelID)
	if p.UserID == "" || p.UserID == w.config.BotID {
		return
	}
	if !w.authorized(p.UserID) {
		if w.bindingCandidate(p) {
			select {
			case w.bindingInbox <- p:
			case <-w.ctx.Done():
			default:
			}
		}
		return
	}
	if !ordinaryPost(p) {
		return
	}
	r := w.room(p.ChannelID)
	_, history := w.service.deps.Links.(InputPositions)
	if command := commandWord(p); priorityCommand(p, command) {
		w.startPriorityCommand(r, p, command, nil)
		if !history {
			return
		}
	}
	w.queueRoomPost(r, p, history)
}

func (w *worker) queueRoomPost(r *room, p post, history bool) {
	r.inboxOnce.Do(func() {
		r.inbox = make(chan post, roomInboxSize)
		w.launch(func() { w.readInbox(r) })
	})
	select {
	case r.inbox <- p:
	case <-w.ctx.Done():
	default:
		if !history {
			r.inboxFull.Store(true)
		}
	}
}

func (w *worker) wakeInput(r *room, link Link) {
	if _, ok := w.service.deps.Links.(InputPositions); ok && link.ConversationID != "" {
		w.queueRoomPost(r, post{}, true)
	}
}

func (w *worker) bindingCandidate(p post) bool {
	if w.boundUser() != "" || !chatintegrations.IsBindingCode(p.Message) {
		return false
	}
	// The socket channel type is an admission hint. The binding worker
	// verifies the channel and its members before charging a guess.
	if (p.channelType == "D" || p.channelType == "") && ordinaryPost(p) && len(p.FileIDs) == 0 {
		return w.service.codes.PendingUntil(w.scope) != nil
	}
	return w.service.codes.Matches(w.scope, p.Message)
}

func ordinaryPost(p post) bool {
	return p.DeleteAt == 0 && p.Type == "" && p.Props["from_webhook"] != "true" && p.Props["from_webhook"] != true
}

func (w *worker) readBindingInbox() {
	// Check binding candidates in WebSocket arrival order across channels.
	// An exposed code is spent before a later DM can present it again.
	for w.ctx.Err() == nil {
		select {
		case <-w.ctx.Done():
			return
		case p := <-w.bindingInbox:
			if w.bindingCandidate(p) {
				w.redeem(p)
			}
		}
	}
}

func (w *worker) readInbox(r *room) {
	for w.ctx.Err() == nil {
		select {
		case <-w.ctx.Done():
			return
		case p := <-r.inbox:
			if store, ok := w.service.deps.Links.(InputPositions); ok {
				w.readChannelInput(r, p, store)
				continue
			}
			w.onPost(r, p)
			if r.inboxFull.Swap(false) && w.boundUser() != "" {
				w.say(w.ctx, r.id, "Pandbox’s message queue was full. Some posts were not delivered to the room.")
			}
		}
	}
}

func (w *worker) onPost(r *room, p post) {
	// Actions and incoming messages share this channel's ordering. Start
	// the send budget after any earlier action releases the room.
	r.mu.Lock()
	ctx, cancel := context.WithTimeout(w.ctx, inboundTimeout)
	defer cancel()
	link, send, _ := w.routePost(ctx, r, p, nil)
	r.mu.Unlock()
	if send {
		w.sendPost(ctx, r, link, p)
	}
}

// Keep commands and reader changes under the room lock. The inbox still
// orders ordinary sends while admission retries independently of that lock.
func (w *worker) routePost(ctx context.Context, r *room, p post, expected *commandTarget) (Link, bool, error) {
	if !w.authorized(p.UserID) {
		return Link{}, false, errRoomAccessDenied
	}
	parsed := parseRoomCommand(p)
	command := parsed.word
	link, err := w.link(ctx, r)
	unlinked := errors.Is(err, ErrNoLink)
	if err != nil && !unlinked {
		if w.checkPostAccess(ctx, r) {
			w.say(ctx, r.id, "Pandbox could not look up this channel’s room. Your post was not sent to the agent.")
		}
		return Link{}, false, err
	}
	// A non-nil target with an empty link requires the channel to still
	// be unlinked. A new generation owns its own input boundary.
	if expected != nil && expected.link != link {
		return Link{}, false, delivery.ErrLinkChanged
	}
	if p.RootID == "" && (command == "new" || command == "connect" && w.service.deps.Connections != nil) {
		handled, err := w.startRoomCommand(ctx, r, p, parsed, link, unlinked, expected)
		if handled || err != nil {
			return Link{}, false, err
		}
	}
	if command == "disconnect" && p.RootID == "" && w.service.deps.Connections != nil {
		if unlinked {
			if w.checkPostAccess(ctx, r) {
				w.say(ctx, r.id, "This chat is not connected. Send connect to choose a session.")
			}
			return Link{}, false, nil
		}
		generation, err := w.roomGeneration(ctx, r, link)
		if err != nil {
			return Link{}, false, err
		}
		return Link{}, false, w.disconnectChat(ctx, r, commandTarget{p, link, generation})
	}
	if unlinked {
		w.clearOutputRecovery(r)
		return Link{}, false, nil
	}
	if w.handleRoomCommand(ctx, r, link, p, command) {
		return Link{}, false, nil
	}
	if w.handleRecapPost(ctx, r, link, p) {
		return Link{}, false, nil
	}
	if err := w.checkRoomAccess(ctx, r); err != nil {
		if _, history := w.service.deps.Links.(InputPositions); !history && errors.Is(err, errRoomAccessUnconfirmed) {
			w.say(w.ctx, r.id, postAccessUnconfirmed)
		}
		return Link{}, false, err
	}
	if err := w.prepareLinkedInput(ctx, link); err != nil {
		if _, history := w.service.deps.Links.(InputPositions); !history {
			w.say(w.ctx, r.id, "The room is temporarily unavailable. Your post was not sent to the agent.")
		}
		return Link{}, false, err
	}
	return link, true, nil
}

// The input reader may have waited for room.mu since authorizing this post.
// Compare its original link and generation before changing any controls.
func (w *worker) startRoomCommand(ctx context.Context, r *room, p post, command roomCommand, link Link, unlinked bool, expected *commandTarget) (bool, error) {
	if command.sandbox != "" && !command.slash && !unlinked {
		if err := w.checkRoomAccess(ctx, r); err != nil {
			return false, err
		}
	} else if !w.checkPostAccess(ctx, r) {
		return true, nil
	}
	var current chatintegrations.ChatLink
	if !unlinked {
		generation, err := w.roomGeneration(ctx, r, link)
		if err != nil {
			return false, err
		}
		if expected != nil && generation != expected.generation {
			return false, delivery.ErrLinkChanged
		}
		current = w.chatAddress(r)
		current.ConversationID, current.Generation = link.ConversationID, generation
	}
	var open chatintegrations.OpenConnect
	if command.word == "connect" {
		var err error
		open, err = w.prepareConnect(ctx, r, p.UserID, command.sandbox, unlinked || command.slash)
		if err != nil || open == nil {
			return false, err
		}
	}
	if unlinked {
		w.startUnlinked(ctx, r, open)
		return true, nil
	}
	return true, w.startLinkedCommand(ctx, r, p, link, current, open)
}

func (w *worker) startLinkedCommand(ctx context.Context, r *room, p post, link Link, current chatintegrations.ChatLink, open chatintegrations.OpenConnect) error {
	connections := w.service.deps.Connections
	if connections == nil {
		if room, ok := w.roomSnapshot(ctx, r, link); ok && room.Status == conversation.StatusActive && room.StopStatus == "" {
			w.refuseLinkedNew(ctx, r, room.Paired())
		} else {
			w.say(ctx, r.id, "Pandbox could not confirm the current connection.")
		}
		return nil
	}
	endpoint := w.connectEndpoint(r, p.UserID, current)
	state, err := connections.CurrentRoom(ctx, w.owner, current, endpoint)
	if err != nil {
		if errors.Is(err, delivery.ErrLinkChanged) {
			return delivery.ErrLinkChanged
		}
		w.say(ctx, r.id, "Pandbox could not confirm the current connection. Send the command again to retry.")
		return nil
	}
	if state.State == chatintegrations.LinkFinishing {
		w.say(ctx, r.id, chatintegrations.ConnectFailure(chatintegrations.ErrLinkFinishing))
		return nil
	}
	if !state.CanRetire {
		if open != nil {
			open(ctx, current)
			return nil
		}
		switch state.State {
		case chatintegrations.LinkEnded:
			w.say(ctx, r.id, "This conversation has ended. Send `disconnect` and then `new` to start another one.")
		case chatintegrations.LinkDeletedAwaitingStop:
			w.say(ctx, r.id, chatintegrations.DeletedSandboxNotice+" Send `disconnect` before starting a new room.")
		case chatintegrations.LinkUnavailable:
			w.say(ctx, r.id, "This sandbox is unavailable. Send `disconnect` before starting a new room.")
		case chatintegrations.LinkLive:
			w.refuseLinkedNew(ctx, r, state.Paired)
		}
		return nil
	}
	if err := connections.Disconnect(ctx, w.owner, current, w.silentEndpoint(r, p.UserID, current)); err != nil {
		if endpoint.Check(ctx) != nil {
			return delivery.ErrLinkChanged
		}
		text := "Pandbox could not confirm disconnection. Send the command again to retry."
		if errors.Is(err, chatintegrations.ErrLinkFinishing) {
			text = chatintegrations.ConnectFailure(err)
		}
		w.say(ctx, r.id, text)
		return nil
	}
	// Readback may have confirmed deletion after the original deadline.
	next, cancel := context.WithTimeout(w.ctx, inboundTimeout)
	defer cancel()
	if w.connectEndpoint(r, p.UserID, chatintegrations.ChatLink{}).Check(next) == nil {
		w.startUnlinked(next, r, open)
	}
	// No position write may cross a generation boundary.
	return delivery.ErrLinkChanged
}

func (w *worker) startUnlinked(ctx context.Context, r *room, open chatintegrations.OpenConnect) {
	if open != nil {
		open(ctx, chatintegrations.ChatLink{})
	} else {
		w.openOrRecoverWizard(ctx, r)
	}
}

func (w *worker) refuseLinkedNew(ctx context.Context, r *room, paired bool) {
	kind := "conversation"
	if paired {
		kind = "pair"
	}
	w.say(ctx, r.id, "A "+kind+" is running in this channel. Close it first with `close`.")
}

func (w *worker) checkPostAccess(ctx context.Context, r *room) bool {
	err := w.checkRoomAccess(ctx, r)
	if errors.Is(err, errRoomAccessUnconfirmed) {
		w.say(w.ctx, r.id, postAccessUnconfirmed)
	}
	return err == nil
}

// currentPost reads the post that the socket notification queued. Its text
// and files can change before the first attempt, but its address cannot.
func (w *worker) currentPost(ctx context.Context, source post) (post, error) {
	current, err := w.client.getPost(ctx, source.ID)
	if errors.Is(err, statusError(http.StatusNotFound)) {
		return post{}, nil // deleted
	}
	if err != nil {
		return post{}, err
	}
	if current.ID != source.ID || current.ChannelID != source.ChannelID ||
		current.UserID != source.UserID || current.RootID != source.RootID {
		return post{}, errFileSource
	}
	current.CreateAt = source.CreateAt
	if !ordinaryPost(current) {
		return post{}, nil
	}
	return current, nil
}

func (w *worker) sendPost(ctx context.Context, r *room, link Link, source post) {
	generation, err := w.roomGeneration(ctx, r, link)
	if err != nil {
		if w.authorized(source.UserID) {
			w.say(w.ctx, r.id, "Pandbox could not confirm this room’s link. Your post was not sent to the agent.")
		}
		return
	}
	target := commandTarget{source, link, generation}
	p, err := w.currentPost(ctx, source)
	if err != nil {
		if w.authorized(source.UserID) {
			w.say(w.ctx, r.id, "Pandbox could not verify the current post. Your post was not sent to the agent.")
		}
		return
	}
	if p.ID == "" {
		return
	}
	if err := w.deliverRoomPost(ctx, r, target, p); err != nil && w.authorized(p.UserID) {
		var preparation inputPreparationError
		if errors.As(err, &preparation) {
			text := attachmentNotice(err)
			if ctx.Err() != nil {
				text = inputPreparationTimeoutNotice
			}
			w.say(w.ctx, r.id, text)
		} else if !errors.Is(err, errRoomAccessDenied) {
			w.say(w.ctx, r.id, "Pandbox could not confirm this post. Check the conversation in Pandbox before resending it.")
		}
	}
}

func (w *worker) deliverRoomPost(ctx context.Context, r *room, target commandTarget, p post) error {
	link, generation := target.link, target.generation
	to := conversation.Primary
	title := "the agent"
	if p.RootID != "" {
		current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
		if err != nil {
			return err
		}
		if current.ID != link.ConversationID {
			return errRoomAccessDenied
		}
		if !current.Paired() {
			w.say(ctx, r.id, "Only top-level messages reach the agent in this channel. Your reply was not sent.")
			return nil
		}
		r.mu.Lock()
		reader := r.output.Reader
		r.mu.Unlock()
		if reader != nil && reader.Generation == generation {
			to = w.threadRole(ctx, reader, link, p.RootID)
		} else {
			to = w.readThreadRole(ctx, link, generation, p.RootID)
		}
		if !to.Valid() {
			w.say(w.ctx, r.id, "Pandbox could not verify which agent owns this thread. Your reply was not sent.")
			return nil
		}
		title = "the " + strings.ToLower(roleLabel(to)) + " agent"
	}
	if len(p.FileIDs) > 0 {
		if err := w.checkCommandTarget(ctx, r, target); err != nil {
			return err
		}
	}
	names, refusals, err := w.uploadPostFiles(ctx, r, link, p)
	if !w.authorized(p.UserID) {
		return errRoomAccessDenied
	}
	if ctx.Err() != nil {
		return inputPreparationError{ctx.Err()}
	}
	if err != nil {
		return inputPreparationError{err}
	}
	if len(refusals) > 0 {
		if err := w.checkCommandTarget(ctx, r, target); err != nil {
			return err
		}
		for _, refusal := range refusals {
			w.replyToCommand(ctx, p, refusal)
		}
	}
	if strings.TrimSpace(p.Message) == "" && len(names) == 0 {
		return nil
	}
	request := conversation.SendRequest{
		OwnerID: w.owner, ConversationID: link.ConversationID, To: to,
		Text: p.Message, Attachments: names, IdempotencyKey: w.key("message", p.ID),
	}
	return w.sendRoomInput(ctx, r, target, request, title)
}
