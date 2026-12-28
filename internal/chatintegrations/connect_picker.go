package chatintegrations

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type ConnectRoom struct {
	SessionID      string
	ConversationID string
	Name           string
	Description    string
	Link           ChatLink
	// Only the copy captured by Continue records which departing
	// generation the deletion warning was shown for.
	warnedFor ChatLink
}

const connectPickerTitle = "Choose a running sandbox to connect:"

func (link ChatLink) ProviderName() string {
	switch link.Provider {
	case IntegrationMattermost:
		return "Mattermost"
	case IntegrationTelegram:
		return "Telegram"
	default:
		return "another chat"
	}
}

func ConnectFailure(err error) string {
	switch {
	case errors.Is(err, ErrLinkFinishing):
		return "This room is still closing or delivering its final updates. Finish any close question and try again shortly."
	case errors.Is(err, ErrConnectBusy):
		return "The other chat is busy. Try connect again."
	case errors.Is(err, ErrConnectNoLink):
		return "The selected session was left unlinked. Send connect to try again."
	case errors.Is(err, ErrConnectUnconfirmed):
		return "Pandbox could not confirm the new chat link. Send connect to check it again."
	case errors.Is(err, ErrConnectPartial):
		return "Pandbox disconnected a chat but could not finish switching. Send connect to check the current links."
	case errors.Is(err, ErrConnectOldChat):
		return "Pandbox could not verify the previous chat. Check the bot’s access there and try connect again."
	default:
		return "The sandbox or its link could not be confirmed. Send connect to refresh the list."
	}
}

func (c *RoomConnections) Confirmation(ctx context.Context, owner string, current ChatLink, target *ConnectRoom, endpoint ChatDetach) (string, error) {
	target.warnedFor = ChatLink{}
	room, err := c.Resolve(ctx, owner, *target)
	if err != nil {
		return "", err
	}
	link, err := c.linkFor(ctx, room.ID)
	if err != nil || link != target.Link {
		return "", errors.Join(ErrConnectRoomChanged, err)
	}
	var lines []string
	if current != (ChatLink{}) {
		departing, err := c.checkDeparture(ctx, owner, current, endpoint)
		if err != nil {
			return "", err
		}
		var text string
		switch departing.State {
		case LinkLive:
			text = "This chat will disconnect from " + departing.Name + ". The session will keep running."
		case LinkEnded:
			text = "This chat will disconnect from the previous room. Its conversation has ended."
		case LinkDeletedAwaitingStop:
			text = "This chat will disconnect from the previous room. " + DeletedSandboxNotice
			target.warnedFor = current
		case LinkUnavailable:
			text = "This chat will disconnect from the previous room. Its sandbox is unavailable."
		default:
			return "", ErrConnectRoomChanged
		}
		lines = append(lines, text)
	}
	if target.Link != (ChatLink{}) {
		lines = append(lines, "This session is connected to another chat in "+target.Link.ProviderName()+". Connecting here disconnects that chat.")
	}
	if len(lines) == 0 {
		return "", nil
	}
	return "Connect to " + target.Name + "?\n\n" + strings.Join(lines, "\n\n"), nil
}

// connectPickerPage leaves room for full repository and agent labels within
// Telegram's message budget, even when both repository names are long.
func connectPickerPage(rooms []ConnectRoom, page, pageSize int) (rows []ConnectRoom, current int, more bool) {
	if pageSize <= 0 {
		pageSize = 2
	}
	current = min(max(page, 0), max(len(rooms)-1, 0)/pageSize)
	end := min(len(rooms), (current+1)*pageSize)
	return rooms[current*pageSize : end], current, end < len(rooms)
}

func (c *RoomConnections) Picker(ctx context.Context, owner string) ([]ConnectRoom, error) {
	return c.picker(ctx, owner, nil)
}

// ConnectDescription formats public picker fields for adapters with room
// for profile and participant details. The default retains the compact view.
type ConnectDescription func(session.Record, conversation.Conversation, string, time.Time) string

func (c *RoomConnections) picker(ctx context.Context, owner string, describe ConnectDescription) ([]ConnectRoom, error) {
	if c == nil || owner == "" {
		return nil, ErrConnectRoomChanged
	}
	sandboxes, err := c.Sandboxes.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	closes, err := c.Store.PendingTabCloses(ctx, terminal.CloseFilter{OwnerID: owner, Fencing: true})
	if err != nil {
		return nil, err
	}
	closing := make(map[string]bool, len(closes))
	for _, close := range closes {
		closing[close.SessionID] = true
	}
	choices, ids, err := c.pickOpenRooms(ctx, owner, sandboxes, closing, describe)
	if err != nil {
		return nil, err
	}
	links, err := c.Store.ChatLinksForConversations(ctx, ids)
	if err != nil {
		return nil, err
	}
	byRoom := make(map[string]ChatLink, len(links))
	for _, link := range links {
		if byRoom[link.ConversationID] != (ChatLink{}) {
			return nil, ErrConnectRoomChanged
		}
		byRoom[link.ConversationID] = link
	}
	for i := range choices {
		choice := &choices[i]
		choice.Link = byRoom[choice.ConversationID]
		if describe == nil && choice.Link != (ChatLink{}) {
			choice.Description += "\nConnected to " + choice.Link.ProviderName()
		}
	}
	return choices, nil
}

func (c *RoomConnections) pickOpenRooms(ctx context.Context, owner string, sandboxes []session.Record, closing map[string]bool, describe ConnectDescription) ([]ConnectRoom, []string, error) {
	var candidates []session.Record
	var sessions, profiles []string
	for _, sandbox := range sandboxes {
		if connectableSandbox(owner, sandbox) && !closing[sandbox.ID] {
			candidates = append(candidates, sandbox)
			sessions = append(sessions, sandbox.ID)
			if sandbox.ProfileID != "" {
				profiles = append(profiles, sandbox.ProfileID)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	rooms, err := c.Store.OpenChatConversations(ctx, owner, sessions)
	if err != nil {
		return nil, nil, err
	}
	bySession := make(map[string]conversation.Conversation, len(rooms))
	// The store returns the same first open ID as OpenConversationIDOn.
	for _, room := range rooms {
		if _, found := bySession[room.SessionID]; !found {
			bySession[room.SessionID] = room
		}
	}
	var names map[string]string
	if describe != nil {
		slices.SortFunc(candidates, func(a, b session.Record) int {
			if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
				return order
			}
			return cmp.Compare(a.ID, b.ID)
		})
		if len(profiles) > 0 {
			// Missing labels must not block connecting to an existing room.
			names, _ = c.Store.ChatProfileNames(ctx, owner, profiles)
		}
	}
	now := time.Now()
	var choices []ConnectRoom
	var ids []string
	for _, sandbox := range candidates {
		room := bySession[sandbox.ID]
		if room.ID == "" || !connectableConversation(owner, sandbox.ID, room.ID, room) {
			continue
		}
		var description string
		if describe != nil {
			description = describe(sandbox, room, names[sandbox.ProfileID], now)
		} else {
			description = describeConnectRoom(sandbox, room)
		}
		choices = append(choices, ConnectRoom{SessionID: sandbox.ID, ConversationID: room.ID, Name: SandboxRoomName(sandbox), Description: description})
		ids = append(ids, room.ID)
	}
	return choices, ids, nil
}

func describeConnectRoom(sandbox session.Record, room conversation.Conversation) string {
	name := SandboxRoomName(sandbox)
	repository := session.SafeRepositoryPath(sandbox.RepositoryPath)
	if repository == "" {
		repository = "No repository"
	}
	mode := "Solo"
	if room.Paired() {
		mode = "Pair"
	}
	description := strings.Join([]string{name, repository, mode}, " · ")
	if header := FormatChatHeader(room.Snapshot(), "", credentials.ChannelHeaderWithoutContext); header != "" {
		description += "\n" + header
	}
	return description
}

// Resolve reads the selected room directly from the store. Its EventSeq includes
// the saved outbox, even when the runner has not published those events yet.
func (c *RoomConnections) Resolve(ctx context.Context, owner string, choice ConnectRoom) (conversation.Conversation, error) {
	sandbox, err := c.Sandboxes.Get(ctx, owner, choice.SessionID)
	if err != nil {
		return conversation.Conversation{}, err
	}
	if sandbox.ID != choice.SessionID || !connectableSandbox(owner, sandbox) {
		return conversation.Conversation{}, ErrConnectRoomChanged
	}
	id, err := c.Store.OpenConversationIDOn(ctx, owner, sandbox.ID)
	if err != nil {
		return conversation.Conversation{}, err
	}
	if id == "" || id != choice.ConversationID {
		return conversation.Conversation{}, ErrConnectRoomChanged
	}
	room, err := c.persistedRoom(ctx, owner, id)
	if err != nil {
		return conversation.Conversation{}, err
	}
	if !connectableConversation(owner, sandbox.ID, id, room) {
		return conversation.Conversation{}, ErrConnectRoomChanged
	}
	return room, nil
}

func connectableSandbox(owner string, sandbox session.Record) bool {
	return sandbox.ID != "" && sandbox.OwnerID == owner && sandbox.IsHeadless() && sandbox.IsReadyForWork()
}

func connectableConversation(owner, sandbox, id string, room conversation.Conversation) bool {
	return room.ID == id && room.OwnerID == owner && room.SessionID == sandbox &&
		room.Status == conversation.StatusActive && room.StopStatus == "" && !room.ServiceControlled
}
