package chatintegrations

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type LinkState uint8

const (
	LinkIndeterminate LinkState = iota
	LinkLive
	LinkFinishing
	LinkEnded
	LinkDeletedAwaitingStop
	LinkUnavailable
)

const DeletedSandboxNotice = "The sandbox has been deleted. Delivery of the last message is not confirmed."

var ErrLinkFinishing = errors.New("the room is closing or still delivering its final updates")

type CurrentRoom struct {
	State     LinkState
	Name      string
	Paired    bool
	CanRetire bool
}

// CurrentRoom follows the exact link verified by the adapter under its room
// lock. An ended conversation can still own a delivery cursor or a close
// question. Only confirmed sandbox closure permits a silent detach.
func (c *RoomConnections) CurrentRoom(ctx context.Context, owner string, link ChatLink, endpoint ChatDetach) (CurrentRoom, error) {
	if link.Generation == "" || link.ChatID == "" || link.Instance == "" || owner == "" || c.Sandboxes == nil {
		return CurrentRoom{}, ErrConnectRoomChanged
	}
	finishing := CurrentRoom{State: LinkFinishing}
	if endpoint.Closing {
		return finishing, nil
	}
	room, err := c.persistedRoom(ctx, owner, link.ConversationID)
	if err != nil {
		return CurrentRoom{}, err
	}
	closes, err := c.Store.PendingTabCloses(ctx, terminal.CloseFilter{OwnerID: owner, SessionID: room.SessionID, Fencing: true})
	if err != nil {
		return CurrentRoom{}, err
	}
	for _, op := range closes {
		if op.SessionID == room.SessionID && (op.State.Pending() || op.State == terminal.CloseQuestion) {
			return finishing, nil
		}
	}
	if !room.Status.Terminal() && room.StopStatus != "" {
		return finishing, nil
	}
	sandbox, err := c.Sandboxes.Get(ctx, owner, room.SessionID)
	if err != nil {
		return CurrentRoom{}, err
	}
	if sandbox.ID != room.SessionID || sandbox.OwnerID != owner || !sandbox.IsHeadless() {
		return CurrentRoom{}, ErrConnectRoomChanged
	}
	if sandbox.Status == session.StateDeleting || sandbox.Status == session.StateCheckingClose || sandbox.Lifecycle.PendingDelete != nil {
		return finishing, nil
	}
	result := CurrentRoom{Name: SandboxRoomName(sandbox), Paired: room.Paired()}
	deleted := sandbox.Status == session.StateDeleted
	if room.Status.Terminal() || deleted {
		// Include the outbox: the public snapshot may still lag the last event.
		if endpoint.Checkpoint == nil {
			return CurrentRoom{}, ErrConnectRoomChanged
		}
		cp, err := endpoint.Checkpoint(ctx)
		if err != nil {
			return CurrentRoom{}, err
		}
		if cp.Generation != link.Generation {
			return CurrentRoom{}, delivery.ErrLinkChanged
		}
		if cp.Seq > room.EventSeq {
			return CurrentRoom{}, ErrConnectRoomChanged
		}
		if !cp.Seeded || cp.Seq < room.EventSeq {
			return finishing, nil
		}
		// Sandbox deletion can finish before the runner records a stop.
		// Even a caught-up cursor may still be owed a terminal event.
		if !room.Status.Terminal() {
			result.State = LinkDeletedAwaitingStop
			return result, nil
		}
		result.State = LinkEnded
		result.CanRetire = room.EventSeq != 0 && (deleted || room.Status == conversation.StatusStopped && room.StatusReason == conversation.ReasonSandboxClosed)
		return result, nil
	}
	if sandbox.Status == session.StateFailed || sandbox.Status == session.StateIncompatible {
		result.State = LinkUnavailable
		return result, nil
	}
	if sandbox.Status != session.StateReady && sandbox.Status != session.StateRunning && sandbox.Status != session.StateProvisioning {
		return CurrentRoom{}, ErrConnectRoomChanged
	}
	id, err := c.Store.OpenConversationIDOn(ctx, owner, room.SessionID)
	if err != nil {
		return CurrentRoom{}, err
	}
	if id != room.ID || room.ServiceControlled || (room.Status != conversation.StatusActive && room.Status != conversation.StatusProvisioning) {
		return CurrentRoom{}, ErrConnectRoomChanged
	}
	result.State = LinkLive
	return result, nil
}

func (c *RoomConnections) checkDeparture(ctx context.Context, owner string, link ChatLink, endpoint ChatDetach) (CurrentRoom, error) {
	current, err := c.CurrentRoom(ctx, owner, link, endpoint)
	if err != nil {
		return CurrentRoom{}, err
	}
	if current.State == LinkFinishing {
		return CurrentRoom{}, ErrLinkFinishing
	}
	if endpoint.Silent && !current.CanRetire {
		return CurrentRoom{}, ErrConnectRoomChanged
	}
	return current, nil
}
