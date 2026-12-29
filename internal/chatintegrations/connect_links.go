package chatintegrations

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const ChatTakenOver = "This chat was disconnected to move the session to another chat."

const (
	chatLinkReadbackTimeout   = 5 * time.Second
	ChatCleanupTimeout        = 5 * time.Second // allows one paced Telegram group write
	ChatConnectStartupTimeout = 10 * time.Second
)

func (endpoint *ChatDetach) noticeAfterUnlink(ctx context.Context) func() {
	if endpoint.Notice == nil {
		return func() {}
	}
	unlink := endpoint.Unlink
	detached := false
	endpoint.Unlink = func(ctx context.Context) error {
		err := unlink(ctx)
		detached = err == nil
		return err
	}
	return func() {
		if detached {
			sendChatNotice(ctx, endpoint.Notice)
		}
	}
}

func sendChatNotice(ctx context.Context, notify func(context.Context)) {
	reply, cancel := context.WithTimeout(context.WithoutCancel(ctx), ChatCleanupTimeout)
	defer cancel()
	notify(reply)
}

// ConfirmChatDelete reads back an ambiguous delete without repeating the write.
func ConfirmChatDelete(ctx context.Context, err error, absent func(context.Context) bool) error {
	if err == nil {
		return nil
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), chatLinkReadbackTimeout)
	defer cancel()
	if absent(read) {
		return nil
	}
	return err
}

// UnderUnlinkedSandbox also fences the existing New and creation-recovery
// inserts, so they cannot reattach a room across a Connect operation.
func (c *RoomConnections) UnderUnlinkedSandbox(ctx context.Context, owner string, room conversation.Conversation, insert func(context.Context, conversation.Conversation) error) error {
	release, closing, err := c.Fence.HoldSessionForConversation(ctx, owner, room.SessionID)
	if err != nil {
		return err
	}
	if closing {
		return conversation.ErrSandboxClosing
	}
	defer release()
	current, err := c.persistedRoom(ctx, owner, room.ID)
	if err != nil {
		return err
	}
	if current.SessionID != room.SessionID || current.StopStatus != "" || current.Status.Terminal() {
		return ErrConnectRoomChanged
	}
	link, err := c.linkFor(ctx, room.ID)
	if err != nil {
		return err
	}
	if link != (ChatLink{}) {
		return ErrConversationLinked
	}
	return insert(ctx, current)
}

// ConfirmOriginRetired is called before deleting an exact link. A saved
// creation origin on a stopped room cannot be discovered again.
func (c *RoomConnections) ConfirmOriginRetired(ctx context.Context, owner, id string) (string, error) {
	room, err := c.persistedRoom(ctx, owner, id)
	if err != nil {
		return "", err
	}
	if room.MattermostOrigin == nil || room.Status.Terminal() || room.StopStatus != "" {
		return room.SessionID, nil
	}
	if err := c.RetireOrigin(ctx, owner, id, *room.MattermostOrigin); err != nil {
		return "", err
	}
	room, err = c.persistedRoom(ctx, owner, id)
	if err == nil && room.MattermostOrigin != nil && !room.Status.Terminal() && room.StopStatus == "" {
		err = ErrConnectRoomChanged
	}
	return room.SessionID, err
}

func (c *RoomConnections) Disconnect(ctx context.Context, owner string, link ChatLink, endpoint ChatDetach) error {
	room, err := c.persistedRoom(ctx, owner, link.ConversationID)
	if err != nil {
		return err
	}
	release, err := c.Fence.HoldSessionForChatUnlink(ctx, owner, room.SessionID)
	if err != nil {
		return err
	}
	defer release()
	if err := endpoint.Check(ctx); err != nil {
		return err
	}
	if _, err := c.checkDeparture(ctx, owner, link, endpoint); err != nil {
		return err
	}
	err = endpoint.Unlink(ctx)
	if err != nil && c.Logger != nil {
		c.Logger.Warn("Messenger detach could not be confirmed", "provider", link.Provider, "session_id", room.SessionID, "conversation_id", room.ID)
	}
	return err
}

func (c *RoomConnections) persistedRoom(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	room, err := c.Store.ConversationByID(ctx, id)
	if err != nil {
		return conversation.Conversation{}, err
	}
	if id == "" || room.ID != id || room.SessionID == "" || room.OwnerID != owner {
		return conversation.Conversation{}, ErrConnectRoomChanged
	}
	return room, nil
}

func (c *RoomConnections) linkFor(ctx context.Context, id string) (ChatLink, error) {
	links, err := c.Store.ChatLinksForConversations(ctx, []string{id})
	if err != nil || len(links) == 0 {
		return ChatLink{}, err
	}
	if len(links) != 1 || links[0].ConversationID != id || links[0].ChatID == "" || links[0].Generation == "" {
		return ChatLink{}, ErrConnectRoomChanged
	}
	return links[0], nil
}
