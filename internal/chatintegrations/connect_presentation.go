package chatintegrations

import (
	"context"
	"errors"
	"strings"
)

const ChatDisconnected = "Chat disconnected. The session is still running."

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
	Connections *RoomConnections
	Owner       string
	ReadLink    func(context.Context) (ChatLink, error)
	Reset       func(ChatLink)
	Render      func(context.Context, ChatLink, ConnectScreen)
	Notice      func(context.Context, string)
	Apply       func(context.Context, ChatLink, ConnectRoom) error
}

func (p ConnectPresentation) Open(ctx context.Context) {
	current, err := p.ReadLink(ctx)
	if err == nil {
		p.Reset(current)
		p.show(ctx, current, 0, "")
	}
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
	rooms, err := p.Connections.Picker(ctx, p.Owner)
	if VerifyChatLink(ctx, current, p.ReadLink) != nil || ctx.Err() != nil {
		return false
	}
	screen := p.pickerScreen(current, rooms, page)
	if err != nil {
		screen = ConnectScreen{Text: ConnectFailure(err)}
	}
	screen.Text = strings.TrimSpace(notice + "\n\n" + screen.Text)
	p.Render(ctx, current, screen)
	return true
}

func (p ConnectPresentation) pickerScreen(current ChatLink, rooms []ConnectRoom, page int) ConnectScreen {
	if len(rooms) == 0 {
		return ConnectScreen{Text: "No running sandboxes are available to connect."}
	}
	rows, page, more := connectPickerPage(rooms, page)
	screen := ConnectScreen{Text: connectPickerTitle}
	for _, room := range rows {
		row := ConnectRow{Text: room.Description}
		if room.Link != (ChatLink{}) && room.Link == current {
			row.Text += "\nConnected here"
		} else {
			row.Action = ConnectAction{"Connect to " + room.Name, func(ctx context.Context) { p.selectRoom(ctx, current, room) }}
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
	confirmation, err := p.Connections.Confirmation(ctx, p.Owner, current, room)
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
			p.Reset(latest)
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
