package chatintegrations

import (
	"context"
	"errors"
	"strings"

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

func (c *RoomConnections) Confirmation(ctx context.Context, owner string, current ChatLink, target ConnectRoom) (string, error) {
	room, err := c.Resolve(ctx, owner, target)
	if err != nil {
		return "", err
	}
	link, err := c.linkFor(ctx, room.ID)
	if err != nil || link != target.Link {
		return "", errors.Join(ErrConnectRoomChanged, err)
	}
	var lines []string
	if current != (ChatLink{}) {
		room, err := c.persistedRoom(ctx, owner, current.ConversationID)
		if err != nil {
			return "", err
		}
		name := LookupRoomName(ctx, c.Sandboxes, owner, room.SessionID)
		lines = append(lines, "This chat will disconnect from "+name+". The session will keep running.")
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
func connectPickerPage(rooms []ConnectRoom, page int) (rows []ConnectRoom, current int, more bool) {
	const pageSize = 2
	current = min(max(page, 0), max(len(rooms)-1, 0)/pageSize)
	end := min(len(rooms), (current+1)*pageSize)
	return rooms[current*pageSize : end], current, end < len(rooms)
}

func (c *RoomConnections) Picker(ctx context.Context, owner string) ([]ConnectRoom, error) {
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
	choices, ids, err := c.pickOpenRooms(ctx, owner, sandboxes, closing)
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
		if choice.Link != (ChatLink{}) {
			choice.Description += "\nConnected to " + choice.Link.ProviderName()
		}
	}
	return choices, nil
}

func (c *RoomConnections) pickOpenRooms(ctx context.Context, owner string, sandboxes []session.Record, closing map[string]bool) ([]ConnectRoom, []string, error) {
	var choices []ConnectRoom
	var ids []string
	for _, sandbox := range sandboxes {
		if !connectableSandbox(owner, sandbox) || closing[sandbox.ID] {
			continue
		}
		id, err := c.Store.OpenConversationIDOn(ctx, owner, sandbox.ID)
		if err != nil {
			return nil, nil, err
		}
		if id == "" {
			continue
		}
		room, err := c.Store.ConversationByID(ctx, id)
		if errors.Is(err, conversation.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if connectableConversation(owner, sandbox.ID, id, room) {
			choices = append(choices, describeConnectRoom(sandbox, room))
			ids = append(ids, id)
		}
	}
	return choices, ids, nil
}

func describeConnectRoom(sandbox session.Record, room conversation.Conversation) ConnectRoom {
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
	return ConnectRoom{SessionID: sandbox.ID, ConversationID: room.ID, Name: name, Description: description}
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
