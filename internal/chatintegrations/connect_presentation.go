package chatintegrations

import (
	"context"
	"errors"
	"strings"
)

const ChatDisconnected = "Chat disconnected."

func ConnectedTo(name string) string { return "Connected to " + name + "." }

type ConnectAction struct {
	Label string
	Run   func(context.Context)
}

type ConnectRow struct {
	Text   string
	Action ConnectAction
}

type ConnectScreen struct {
	Text    string
	Rows    []ConnectRow
	Actions []ConnectAction
}

// ConnectPresentation owns one picker in an adapter's room lock. The
// adapter attaches the resulting choices to its existing callback fence.
type ConnectPresentation struct {
	PageSize    int
	Describe    ConnectDescription
	FormatRow   func(number int, room ConnectRoom, here bool) (text, button string)
	Connections *RoomConnections
	Owner       string
	Endpoint    func(ChatLink) ChatDetach
	ReadLink    func(context.Context) (ChatLink, error)
	Reset       func(ChatLink)
	Render      func(context.Context, ChatLink, ConnectScreen)
	Notice      func(context.Context, string)
	Apply       func(context.Context, ChatLink, ConnectRoom) error
}

func (p ConnectPresentation) Open(ctx context.Context) {
	current, err := p.ReadLink(ctx)
	if err == nil {
		p.OpenCurrent(ctx, current)
	}
}

func (p ConnectPresentation) OpenCurrent(ctx context.Context, current ChatLink) {
	p.Reset(current)
	p.show(ctx, current, 0, "")
}

// OpenConnect runs the selection under the room lock, after the adapter
// has handled any finished link. A nil selection leaves the message as input.
type OpenConnect func(context.Context, ChatLink)

// ByName looks through the same choices as the menu, including later pages.
// Do not reset controls or retire a link until a bare command is recognized.
func (p ConnectPresentation) ByName(ctx context.Context, name string, explicit bool) (OpenConnect, error) {
	rooms, err := p.Connections.picker(ctx, p.Owner, p.Describe)
	if err != nil && !explicit {
		return nil, err
	}
	var selected *ConnectRoom
	for i := range rooms {
		if strings.EqualFold(rooms[i].Name, name) {
			selected = &rooms[i]
			break
		}
	}
	if selected == nil && !explicit {
		return nil, nil
	}
	return func(ctx context.Context, current ChatLink) {
		if VerifyChatLink(ctx, current, p.ReadLink) != nil || ctx.Err() != nil {
			return
		}
		p.Reset(current)
		switch {
		case err != nil:
			p.Render(ctx, current, ConnectScreen{Text: ConnectFailure(err)})
		case selected == nil:
			p.renderPicker(ctx, current, rooms, 0, "No sandbox with that name is available to connect.")
		case selected.Link != (ChatLink{}) && selected.Link == current:
			p.Render(ctx, current, ConnectScreen{Text: "This chat is already connected to " + selected.Name + "."})
		default:
			p.selectRoom(ctx, current, *selected)
		}
	}, nil
}

func VerifyChatLink(ctx context.Context, expected ChatLink, read func(context.Context) (ChatLink, error)) error {
	current, err := read(ctx)
	if err != nil || current != expected {
		return errors.Join(ErrConnectRoomChanged, err)
	}
	return nil
}

func (p ConnectPresentation) show(ctx context.Context, current ChatLink, page int, notice string) bool {
	if VerifyChatLink(ctx, current, p.ReadLink) != nil {
		return false
	}
	rooms, err := p.Connections.picker(ctx, p.Owner, p.Describe)
	if VerifyChatLink(ctx, current, p.ReadLink) != nil || ctx.Err() != nil {
		return false
	}
	if err != nil {
		p.Render(ctx, current, ConnectScreen{Text: strings.TrimSpace(notice + "\n\n" + ConnectFailure(err))})
	} else {
		p.renderPicker(ctx, current, rooms, page, notice)
	}
	return true
}

func (p ConnectPresentation) renderPicker(ctx context.Context, current ChatLink, rooms []ConnectRoom, page int, notice string) {
	screen := p.pickerScreen(current, rooms, page)
	screen.Text = strings.TrimSpace(notice + "\n\n" + screen.Text)
	p.Render(ctx, current, screen)
}

func (p ConnectPresentation) pickerScreen(current ChatLink, rooms []ConnectRoom, page int) ConnectScreen {
	if len(rooms) == 0 {
		return ConnectScreen{Text: "No running sandboxes are available to connect."}
	}
	rows, page, more := connectPickerPage(rooms, page, p.PageSize)
	screen := ConnectScreen{Text: connectPickerTitle}
	for i, room := range rows {
		here := room.Link != (ChatLink{}) && room.Link == current
		row := ConnectRow{Text: room.Description}
		label := "Connect to " + room.Name
		if p.FormatRow != nil {
			row.Text, label = p.FormatRow(page*p.PageSize+i+1, room, here)
		} else if here {
			row.Text += "\nConnected here"
		}
		if !here {
			row.Action = ConnectAction{label, func(ctx context.Context) { p.selectRoom(ctx, current, room) }}
		}
		screen.Rows = append(screen.Rows, row)
	}
	if page > 0 {
		screen.Actions = append(screen.Actions, ConnectAction{"Previous page", func(ctx context.Context) { p.show(ctx, current, page-1, "") }})
	}
	if more {
		screen.Actions = append(screen.Actions, ConnectAction{"Next page", func(ctx context.Context) { p.show(ctx, current, page+1, "") }})
	}
	return screen
}

func (p ConnectPresentation) selectRoom(ctx context.Context, current ChatLink, room ConnectRoom) {
	if VerifyChatLink(ctx, current, p.ReadLink) != nil {
		return
	}
	var endpoint ChatDetach
	if current != (ChatLink{}) {
		endpoint = p.Endpoint(current)
	}
	confirmation, err := p.Connections.Confirmation(ctx, p.Owner, current, &room, endpoint)
	if err != nil {
		notice := ConnectFailure(err)
		if !p.show(ctx, current, 0, notice) {
			p.sendNotice(ctx, notice)
		}
		return
	}
	apply := func(ctx context.Context) { p.apply(ctx, current, room) }
	if confirmation == "" {
		apply(ctx)
		return
	}
	if VerifyChatLink(ctx, current, p.ReadLink) == nil {
		p.Render(ctx, current, ConnectScreen{Text: confirmation, Actions: []ConnectAction{
			{"Continue", apply}, {"Cancel", func(ctx context.Context) { p.show(ctx, current, 0, "") }},
		}})
	}
}

func (p ConnectPresentation) apply(ctx context.Context, current ChatLink, room ConnectRoom) {
	err := p.Apply(ctx, current, room)
	if err == nil {
		return
	}
	notice := ConnectFailure(err)
	// A confirmed detach can consume the mutation deadline. Report its
	// outcome through the adapter's access check without waiting on a picker read.
	if ctx.Err() != nil || errors.Is(err, ErrConnectNoLink) || errors.Is(err, ErrConnectPartial) || errors.Is(err, ErrConnectUnconfirmed) {
		p.sendNotice(ctx, notice)
		return
	}
	latest, readErr := p.ReadLink(ctx)
	if readErr == nil {
		if latest != current {
			return // A stale action must not reset the new generation's controls.
		}
		if p.show(ctx, latest, 0, notice) {
			return
		}
	}
	p.sendNotice(ctx, notice)
}

func (p ConnectPresentation) sendNotice(ctx context.Context, text string) {
	sendChatNotice(ctx, func(reply context.Context) { p.Notice(reply, text) })
}
