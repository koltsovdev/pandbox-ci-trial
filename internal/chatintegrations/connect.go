package chatintegrations

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

// ChatLink identifies one persisted delivery generation, independent of the
// worker or bot credentials that currently own its provider.
type ChatLink struct {
	Provider       ConversationIntegration
	Instance       string
	ChatID         string
	ConversationID string
	Generation     string
}

func (link ChatLink) address() ChatLink {
	link.ConversationID, link.Generation = "", ""
	return link
}

type RoomConnectionStore interface {
	OpenChatConversations(context.Context, string, []string) ([]conversation.Conversation, error)
	ChatProfileNames(context.Context, string, []string) (map[string]string, error)
	PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error)
	OpenConversationIDOn(context.Context, string, string) (string, error)
	ConversationByID(context.Context, string) (conversation.Conversation, error)
	ChatLinksForConversations(context.Context, []string) ([]ChatLink, error)
}

type ConnectionSandboxes interface {
	List(context.Context, string) ([]session.Record, error)
	Get(context.Context, string, string) (session.Record, error)
}

type RoomConnections struct {
	Store        RoomConnectionStore
	Sandboxes    ConnectionSandboxes
	Fence        ChatLinkFence
	Mattermost   ChatLinkDetacher
	Telegram     ChatLinkDetacher
	RetireOrigin func(context.Context, string, string, conversation.MattermostOrigin) error
	Logger       *slog.Logger
}

type ChatLinkFence interface {
	conversation.SessionFence
	HoldSessionForChatUnlink(context.Context, string, string) (func(), error)
}

// A reserved detach holds the remote room lock. Check and Unlink never take
// another room lock. Both calls run under the sandbox gates during cutover.
type ChatDetach struct {
	Checkpoint func(context.Context) (delivery.Checkpoint, error)
	Closing    bool // the local close watcher still owns its result
	Silent     bool // automatic retirement requires a confirmed sandbox close
	Check      func(context.Context) error
	Unlink     func(context.Context) error
	Notice     func(context.Context)
}

type ChatLinkDetacher interface {
	ReserveChatDetach(context.Context, string, ChatLink) (ChatDetach, func(), error)
}

type ConnectRequest struct {
	Owner   string
	Address ChatLink // provider, instance and chat of the receiver
	Current ChatLink // exact departing generation or zero
	Target  ConnectRoom
	Receive ChatDetach // Check also works when Current is zero
	Prepare func(context.Context) error
	Insert  func(context.Context, conversation.Conversation) (generation string, err error)
}

var (
	ErrConnectRoomChanged = errors.New("the available sandbox or chat link changed")
	ErrConnectBusy        = errors.New("the other chat is busy")
	ErrConnectOldChat     = errors.New("the previous chat cannot be verified")
	ErrConnectPartial     = errors.New("a chat was detached before the switch failed")
	ErrConnectNoLink      = errors.New("the selected session was left unlinked")
	ErrConnectUnconfirmed = errors.New("the link insert could not be confirmed")
	ErrConversationLinked = errors.New("the conversation already has a chat link")
)

// Switch runs with the receiving room locked. The old adapter can reserve
// its lock once without waiting. Only after both room locks are held can we
// take any sandbox gates and compare the generations from the confirmation.
func (c *RoomConnections) Switch(ctx context.Context, req ConnectRequest) (conversation.Conversation, error) {
	var remote ChatDetach
	if old := req.Target.Link; old != (ChatLink{}) {
		adapter := c.Telegram
		if old.Provider == IntegrationMattermost {
			adapter = c.Mattermost
		}
		if adapter == nil || old.address() == req.Address {
			return conversation.Conversation{}, ErrConnectRoomChanged
		}
		detach, release, err := adapter.ReserveChatDetach(ctx, req.Owner, old)
		if err != nil {
			return conversation.Conversation{}, err
		}
		defer release()
		remote = detach
		// Notify after the sandbox gates release and before unlocking the old room.
		defer remote.noticeAfterUnlink(ctx)()
	}
	sessions := []string{req.Target.SessionID}
	if req.Current != (ChatLink{}) {
		room, err := c.persistedRoom(ctx, req.Owner, req.Current.ConversationID)
		if err != nil {
			return conversation.Conversation{}, err
		}
		if room.SessionID != req.Target.SessionID {
			sessions = append(sessions, room.SessionID)
		}
	}
	slices.Sort(sessions)
	for _, id := range sessions {
		release, err := c.holdSwitchGate(ctx, req.Owner, id, id == req.Target.SessionID)
		if err != nil {
			return conversation.Conversation{}, err
		}
		defer release()
	}
	room, err := c.switchLocked(ctx, req, remote)
	c.logSwitchResult(req, err)
	return room, err
}

func (c *RoomConnections) logSwitchResult(req ConnectRequest, err error) {
	if c.Logger == nil {
		return
	}
	var outcome string
	switch {
	case errors.Is(err, ErrConnectNoLink):
		outcome = "unlinked"
	case errors.Is(err, ErrConnectUnconfirmed):
		outcome = "unconfirmed"
	case errors.Is(err, ErrConnectPartial):
		outcome = "partial"
	default:
		return
	}
	c.Logger.Warn("Messenger switch did not establish the requested link", "provider", req.Address.Provider,
		"session_id", req.Target.SessionID, "conversation_id", req.Target.ConversationID, "outcome", outcome)
}

func (c *RoomConnections) holdSwitchGate(ctx context.Context, owner, id string, selected bool) (func(), error) {
	if !selected {
		return c.Fence.HoldSessionForChatUnlink(ctx, owner, id)
	}
	release, closing, err := c.Fence.HoldSessionForConversation(ctx, owner, id)
	if closing {
		return nil, conversation.ErrSandboxClosing
	}
	return release, err
}

func (c *RoomConnections) switchLocked(ctx context.Context, req ConnectRequest, remote ChatDetach) (conversation.Conversation, error) {
	room, err := c.Resolve(ctx, req.Owner, req.Target)
	if err != nil {
		return conversation.Conversation{}, err
	}
	if err := req.Receive.Check(ctx); err != nil {
		return conversation.Conversation{}, err
	}
	link, err := c.linkFor(ctx, room.ID)
	if err != nil || link != req.Target.Link {
		return conversation.Conversation{}, errors.Join(ErrConnectRoomChanged, err)
	}
	if remote.Closing {
		return conversation.Conversation{}, ErrLinkFinishing
	}
	if remote.Check != nil {
		if err := remote.Check(ctx); err != nil {
			return conversation.Conversation{}, err
		}
	}
	// Neither chat may be detached before rechecking the departing room
	// under its gate. A close can start while Continue is on screen.
	if req.Current != (ChatLink{}) {
		departing, err := c.checkDeparture(ctx, req.Owner, req.Current, req.Receive)
		if err != nil {
			return conversation.Conversation{}, err
		}
		if departing.State == LinkDeletedAwaitingStop && req.Target.warnedFor != req.Current {
			return conversation.Conversation{}, ErrConnectRoomChanged
		}
	}
	if remote.Unlink != nil {
		if err := remote.Unlink(ctx); err != nil {
			return conversation.Conversation{}, err
		}
	}
	if req.Current != (ChatLink{}) {
		if err := req.Receive.Unlink(ctx); err != nil {
			if remote.Unlink != nil {
				err = errors.Join(ErrConnectPartial, err)
			}
			return conversation.Conversation{}, err
		}
	}
	if req.Prepare != nil {
		if err := req.Prepare(ctx); err != nil {
			return conversation.Conversation{}, errors.Join(ErrConnectNoLink, err)
		}
	}
	return c.insertFreshLink(ctx, req)
}

func (c *RoomConnections) insertFreshLink(ctx context.Context, req ConnectRequest) (conversation.Conversation, error) {
	// Refresh after the old readers and any provider cleanup have finished.
	// The saved outbox advances this cursor even before its events are visible.
	room, err := c.Resolve(ctx, req.Owner, req.Target)
	if err != nil {
		return conversation.Conversation{}, errors.Join(ErrConnectNoLink, err)
	}
	if origin := room.MattermostOrigin; req.Target.Link == (ChatLink{}) && origin != nil &&
		(req.Address.Provider != IntegrationMattermost || req.Address.Instance != origin.Instance || req.Address.ChatID != origin.ChannelID) {
		if _, err := c.ConfirmOriginRetired(ctx, req.Owner, room.ID); err != nil {
			return conversation.Conversation{}, errors.Join(ErrConnectNoLink, err)
		}
		room, err = c.Resolve(ctx, req.Owner, req.Target)
		if err != nil {
			return conversation.Conversation{}, errors.Join(ErrConnectNoLink, err)
		}
	}
	if generation, err := req.Insert(ctx, room); err != nil {
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), chatLinkReadbackTimeout)
		defer cancel()
		found, readErr := c.linkFor(read, room.ID)
		if readErr == nil && found.address() == req.Address && generation != "" && found.Generation == generation {
			return room, nil
		}
		if readErr == nil && found == (ChatLink{}) && !errors.Is(err, ErrConnectUnconfirmed) {
			return conversation.Conversation{}, errors.Join(ErrConnectNoLink, err)
		}
		return conversation.Conversation{}, errors.Join(ErrConnectUnconfirmed, err, readErr)
	}
	return room, nil
}
