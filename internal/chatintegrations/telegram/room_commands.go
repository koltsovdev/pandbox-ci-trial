package telegram

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const roomCommandUsage = "Send the command on its own as a new message in the chat."

type roomCommand struct {
	kind     string
	sandbox  string
	role     conversation.Role
	explicit bool
	ignore   bool
}

func roomCommandBody(text string) (word, rest string) {
	text = strings.TrimSpace(text)
	if end := strings.IndexFunc(text, unicode.IsSpace); end != -1 {
		return text[:end], strings.TrimSpace(text[end:])
	}
	return text, ""
}

func parseRoomCommand(m message, username string) roomCommand {
	if m.ExternalReply != nil {
		return roomCommand{}
	}
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	word, rest := roomCommandBody(text)
	word = strings.ToLower(word)
	slash := strings.HasPrefix(word, "/")
	word = strings.TrimPrefix(word, "/")
	name, account, addressed := strings.Cut(word, "@")
	role := conversation.Primary
	switch name {
	case "model_peer", "cancel_peer":
		if !slash {
			return roomCommand{}
		}
		name = strings.TrimSuffix(name, "_peer")
		role = conversation.Peer
	case "status", "model", "messenger", "cancel", "close", "recap", "new", "fast", "peer", "connect", "disconnect":
	default:
		return roomCommand{}
	}
	if slash && addressed && (account == "" || !strings.EqualFold(account, strings.TrimPrefix(username, "@"))) {
		return roomCommand{ignore: true}
	}
	if addressed && !slash || !slash && name == "peer" {
		return roomCommand{}
	}
	if role == conversation.Primary && (name == "cancel" || name == "model") && strings.EqualFold(rest, "peer") {
		role, rest = conversation.Peer, ""
	}
	if name == "connect" && rest != "" && !strings.ContainsFunc(rest, unicode.IsSpace) &&
		!m.IsTopic && m.ReplyTo == nil && !m.hasFile() && m.MediaGroup == "" && m.Text != "" {
		return roomCommand{kind: name, sandbox: rest, explicit: slash}
	}
	if name != "peer" && rest != "" {
		if slash {
			return roomCommand{kind: "refuse"}
		}
		return roomCommand{} // Bare command words remain exact matches.
	}
	if m.IsTopic || m.ReplyTo != nil && name != "peer" && name != "cancel" && name != "model" {
		return roomCommand{kind: "refuse"}
	}
	if name == "peer" {
		return roomCommand{} // Addressed input, verified in routeInput.
	}
	if name == "cancel" || name == "model" {
		return roomCommand{kind: name, role: role, explicit: role == conversation.Peer}
	}
	return roomCommand{kind: name}
}

func (w *worker) handleCommand(ctx context.Context, r *room, link Link, m message, command roomCommand) bool {
	switch command.kind {
	case "status":
		w.status(ctx, r, link)
	case "connect":
		if w.service.deps.Connections != nil {
			w.openConnect(ctx, r, m.From.ID)
		}
	case "disconnect":
		if w.service.deps.Connections != nil {
			if target, ok := w.commandLink(ctx, r, link, m, true); ok {
				w.disconnectChat(ctx, r, m.From.ID, target)
			}
		}
	case "new":
		if w.replaceFinishedRoom(ctx, r, link, m) {
			return true
		}
		if current, ok := w.getRoom(ctx, r, link); ok {
			kind := "conversation"
			if current.Paired() {
				kind = "pair"
			}
			text := "A " + kind + " is running in this channel. Close it first with /close."
			if current.Status.Terminal() {
				text = "This conversation has ended. Send /disconnect before starting a new one."
			}
			if r.wizardBlockedID == current.ID && r.wizardBlocked != "" && r.wizardCard != nil {
				w.show(ctx, r, link, text)
			} else {
				w.say(ctx, r, text)
			}
		}
	case "fast":
		w.say(ctx, r, "/fast is not available for a running conversation.")
	case "refuse":
		w.say(ctx, r, roomCommandUsage)
	case "model", "messenger", "close", "recap":
		target, ok := w.commandLink(ctx, r, link, m, command.kind == "close" || command.kind == "recap")
		if !ok {
			return true
		}
		switch command.kind {
		case "model":
			if role, ok := w.commandRole(ctx, r, target, m, command); ok {
				w.openRoomModel(ctx, r, target, role)
			}
		case "messenger":
			r.form = controlView{target: target}
			w.chooseRoomMessenger(ctx, r, target, "")
		case "close":
			w.closeRoom(ctx, r, target, m)
		case "recap":
			w.toggleRecap(ctx, r, target, m.ID)
		}
	case "cancel":
		// Cancel is dispatched before the ordered inbox.
	default:
		return false
	}
	return true
}

func (w *worker) commandLink(ctx context.Context, r *room, link Link, m message, fenceDate bool) (linkedRoom, bool) {
	cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil || cp.Generation == "" {
		w.say(ctx, r, "Pandbox could not confirm this chat’s room. Send the command again to retry.")
		return linkedRoom{}, false
	}
	target := linkedRoom{link: link, generation: cp.Generation}
	if fenceDate && (m.Date <= 0 || !afterRoomLink(m.Date, cp)) {
		if m.Date > 0 && !cp.LinkedAt.IsZero() && m.Date == cp.LinkedAt.Unix() {
			command := parseRoomCommand(m, w.config.Username)
			if shortcut := command.retryShortcut(); shortcut != "" {
				w.sayToLink(ctx, r, target, "The room just opened. "+commandRetryHint(m, shortcut)+".")
			}
		}
		return linkedRoom{}, false
	}
	return target, true
}

// Telegram timestamps have only second precision. A retained update in
// the link's creation second cannot prove it addressed this generation.
func afterRoomLink(date int64, cp delivery.Checkpoint) bool {
	return cp.LinkedAt.IsZero() || date > cp.LinkedAt.Unix()
}

func (w *worker) startCancel(r *room, m message, command roomCommand, settled func()) {
	if _, exists := r.priority.LoadOrStore(m.ID, struct{}{}); exists {
		if settled != nil {
			settled()
		}
		return
	}
	if !w.launch(func() {
		defer r.priority.Delete(m.ID)
		defer func() {
			if settled != nil && w.ctx.Err() == nil {
				settled()
			}
		}()
		ctx, stop := context.WithTimeout(w.ctx, roomUpdateBudget)
		defer stop()
		if w.pendingChatMigration(r.id) != nil || w.access(ctx, r.id, m.From.ID) != nil {
			w.retryCommandPrivately(ctx, m, cancelShortcut(command.role))
			return
		}
		link, err := w.link(ctx, r)
		if err != nil {
			w.retryCommandPrivately(ctx, m, cancelShortcut(command.role))
			return
		}
		if link == (Link{}) {
			w.say(ctx, r, "This chat has no Pandbox room. Send /new to set one up.")
			return
		}
		target, ok := w.commandLink(ctx, r, link, m, true)
		if !ok {
			return
		}
		role, ok := w.commandRole(ctx, r, target, m, command)
		if !ok {
			return
		}
		current, ok := w.getRoom(ctx, r, link)
		if ok {
			w.cancelCommand(ctx, r, target, current, m, role)
		}
	}) {
		r.priority.Delete(m.ID)
	}
}

func (c roomCommand) retryShortcut() string {
	switch c.kind {
	case "cancel":
		return cancelShortcut(c.role)
	case "close":
		return "/close"
	case "recap":
		return "/recap"
	case "disconnect":
		return "/disconnect"
	default:
		return ""
	}
}

func cancelShortcut(role conversation.Role) string {
	if role == conversation.Peer {
		return "/cancel_peer"
	}
	return "/cancel"
}

func commandSourceChat(source chat) string {
	if !source.group() {
		return "this private chat"
	}
	title := strings.Join(strings.Fields(cardPlainText.Replace(source.Title)), " ")
	if title == "" {
		return "the original Telegram group"
	}
	return "“" + splitText(title, 160)[0] + "”"
}

func commandRetryHint(source message, shortcut string) string {
	hint := "Send " + shortcut + " again"
	if source.ReplyTo != nil && strings.HasPrefix(shortcut, "/cancel") {
		hint += " as a reply to the same message"
	}
	return hint
}

func (w *worker) retryCommandPrivately(ctx context.Context, source message, shortcut string) {
	if source.From == nil || source.From.ID != w.bound.Load() {
		return
	}
	owner := source.From.ID
	_ = w.send(ctx, w.room(owner), sendMessage{
		ChatID: owner,
		Text:   "Pandbox could not confirm access to the chat. " + commandRetryHint(source, shortcut) + " in " + commandSourceChat(source.Chat) + ".",
	}, func(ctx context.Context) error {
		return w.access(ctx, owner, owner)
	})
}

func (w *worker) commandRole(ctx context.Context, r *room, target linkedRoom, m message, command roomCommand) (conversation.Role, bool) {
	if m.ReplyTo == nil {
		return command.role, true
	}
	role := w.posts.role(agentPostKey{bot: w.config.BotID, chat: r.id, message: m.ReplyTo.ID}, target)
	if !role.Valid() {
		w.sayUnverifiedReply(ctx, r, target, m)
		return "", false
	}
	if command.explicit && role != command.role {
		w.sayToLink(ctx, r, target, "This reply addresses the "+roleName(role)+" agent. Send the command as a new message to target Peer.")
		return "", false
	}
	return role, true
}

func (w *worker) cancelCommand(ctx context.Context, r *room, target linkedRoom, current conversation.Conversation, m message, role conversation.Role) {
	participant := current.Participant(role)
	if participant == nil || participant.State != conversation.AgentWorking || participant.TurnID == "" {
		w.say(ctx, r, "No confirmed current "+roleName(role)+" turn to cancel."+peerCommandHint(current, role, "cancel"))
		return
	}
	if participant.TurnStartedAt == nil || participant.TurnStartedAt.Unix() >= m.Date {
		w.sayToLink(ctx, r, target, "No confirmed current "+roleName(role)+" turn to cancel. Send "+cancelShortcut(role)+" again.")
		return
	}
	turn := chatintegrations.CancelTurn{Role: role, TurnID: participant.TurnID}
	request := turn.Request(w.owner, current.ID, w.actionKey(r, "cancel", idString(m.ID)))
	name := agentKindName(participant.Spec)
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, 5*time.Second) {
		if w.bound.Load() != m.From.ID || w.pendingChatMigration(r.id) != nil {
			return
		}
		err := w.authorize(ctx, target.link, target.generation)
		if errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, ErrNoLink) {
			return
		}
		if errors.Is(err, errAccessDenied) {
			w.retryCommandPrivately(ctx, m, cancelShortcut(role))
			return
		}
		if err == nil {
			_, err = w.service.deps.Conversations.RequestOperation(ctx, request)
			if err == nil {
				return // The durable operation event carries the accepted outcome.
			}
			if notice := chatintegrations.CancelRefusal(err, name, current.Paired(), "send /close as a new top-level message in the chat"); notice != "" {
				w.say(ctx, r, notice)
				return
			}
		}
		if !wait(ctx, delay) {
			break
		}
	}
	if w.ctx.Err() == nil {
		w.say(w.ctx, r, "Could not confirm cancellation of "+name+"'s turn.")
	}
}

func peerCommandHint(current conversation.Conversation, role conversation.Role, command string) string {
	if role == conversation.Primary && current.Paired() {
		return " To target Peer, send /" + command + "_peer."
	}
	return ""
}
