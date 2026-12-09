package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func (w *worker) actionKey(r *room, action, key string) string {
	return fmt.Sprintf("telegram:%d:%d:%s:%s", w.config.BotID, r.id, action, key)
}

func (w *worker) home(ctx context.Context, r *room, _ Link) {
	if r.id != w.bound.Load() || r.newHintSent || r.wizard != nil {
		return
	}
	r.newHintSent = true
	w.say(ctx, r, "Send /new to set up a Pandbox room for this chat.")
}

func readyText(name string, paired bool) string {
	var text strings.Builder
	if name == chatintegrations.UnnamedRoom {
		name = "This room"
	}
	fmt.Fprintf(&text, "%s is ready. New messages go to the Primary agent.", name)
	if paired {
		text.WriteString(" Reply to an agent message to continue with that agent.")
	}
	text.WriteString("\n\nTelegram commands")
	for _, command := range telegramRoomCommands(paired) {
		word := command.Command
		if word == "peer" {
			word += " <message>"
		}
		fmt.Fprintf(&text, "\n/%s · %s", word, command.Description)
	}
	return text.String()
}

func (w *worker) readyRoom(ctx context.Context, r *room, link Link, created conversation.Conversation) {
	name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, created.SessionID)
	w.show(ctx, r, link, readyText(name, created.Paired()))
	r.menu = nil
}

func (w *worker) getRoom(ctx context.Context, r *room, link Link) (conversation.Conversation, bool) {
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || current.ID != link.ConversationID {
		w.say(ctx, r, "Pandbox could not read the room. Send the command again to retry.")
		return conversation.Conversation{}, false
	}
	return current, true
}

type linkedRoom struct {
	link       Link
	generation string
}

type closeView struct {
	controlView
	operation string
	state     terminal.CloseState
	watching  bool
	paired    bool
}

func (w *worker) closeRoom(ctx context.Context, r *room, target linkedRoom, m message) {
	current, ok := w.getRoom(ctx, r, target.link)
	if !ok {
		return
	}
	if current.SessionID == "" {
		what := "the conversation"
		if current.Paired() {
			what = "the pair"
		}
		w.say(ctx, r, "Nothing to close yet: "+what+" is still being created. When it is ready, send /close again.")
		return
	}
	if r.closing.target != target {
		r.closing = closeView{controlView: controlView{target: target}}
	}
	view := &r.closing
	view.paired = current.Paired()
	if view.card.id == 0 {
		view.card.postUnconfirmed = false
		w.showControl(ctx, r, &view.controlView, target, "Closing room…")
	}
	if w.authorize(ctx, target.link, target.generation) != nil {
		return
	}
	op, err := w.roomClose().Begin(ctx, current.SessionID, w.actionKey(r, "close", idString(m.ID)))
	if err != nil {
		w.closeFailed(ctx, r, target, err)
		return
	}
	if op.ID == "" || op.OwnerID != w.owner || op.SessionID != current.SessionID || op.TerminalID != "" {
		w.closeFailed(ctx, r, target, chatintegrations.ErrCloseTargetChanged)
		return
	}
	if view.operation != op.ID {
		view.operation, view.watching = op.ID, false
	}
	w.presentClose(ctx, r, target, op)
}

func (w *worker) presentClose(ctx context.Context, r *room, target linkedRoom, op terminal.CloseOperation) {
	view := &r.closing
	view.state = op.State
	switch op.State {
	case terminal.CloseStopping, terminal.CloseClosing, terminal.CloseDeleting:
		text := "Pandbox is closing the room."
		if op.State == terminal.CloseStopping {
			text = "Pandbox is stopping the conversation."
		} else if op.State == terminal.CloseDeleting {
			text = "Pandbox is deleting the sandbox."
		}
		w.showControl(ctx, r, &view.controlView, target, text, choice{"Refresh close", func(ctx context.Context, _ string) {
			refreshed, valid := w.loadClose(ctx, op)
			if !valid {
				w.closeFailed(ctx, r, target, nil)
				return
			}
			w.presentClose(ctx, r, target, refreshed)
		}})
		if !view.watching {
			view.watching = w.launch(func() { w.watchClose(r, target, op) })
		}
	case terminal.CloseQuestion:
		text, offered := chatintegrations.CloseQuestion(op)
		var choices []choice
		for _, item := range offered {
			choices = append(choices, choice{item.Label, func(ctx context.Context, _ string) {
				w.answerClose(ctx, r, target, op, item.Answer)
			}})
		}
		w.showControl(ctx, r, &view.controlView, target, text, choices...)
	case terminal.CloseKept, terminal.CloseDeleted, terminal.CloseClosed:
		w.finishClose(ctx, r, target, op)
	case terminal.CloseFailed:
		w.showControl(ctx, r, &view.controlView, target, "This step could not be completed. Send /close to retry this step.")
	default:
		w.closeFailed(ctx, r, target, nil)
	}
}

func (w *worker) loadClose(ctx context.Context, expected terminal.CloseOperation) (terminal.CloseOperation, bool) {
	op, err := w.service.deps.CloseOps.LoadTabClose(ctx, expected.ID)
	return op, err == nil && op.ID == expected.ID && op.OwnerID == expected.OwnerID &&
		op.SessionID == expected.SessionID && op.TerminalID == ""
}

func (w *worker) watchClose(r *room, target linkedRoom, expected terminal.CloseOperation) {
	for wait(w.ctx, 2*time.Second) {
		ctx, stop := context.WithTimeout(w.ctx, roomActionTimeout)
		r.mu.Lock()
		view := &r.closing
		same := view.target == target && view.operation == expected.ID && view.state.Pending()
		if same {
			op, valid := w.loadClose(ctx, expected)
			if valid && (op.State != view.state || view.card.text == "") && w.authorize(ctx, target.link, target.generation) == nil {
				w.presentClose(ctx, r, target, op)
				same = view.state.Pending()
			}
		}
		if same {
			cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, target.link)
			same = !errors.Is(err, delivery.ErrLinkChanged) && (err != nil || cp.Generation == target.generation)
		}
		if !same && view.target == target && view.operation == expected.ID {
			view.watching = false
		}
		r.mu.Unlock()
		stop()
		if !same {
			return
		}
	}
}

func (w *worker) answerClose(ctx context.Context, r *room, target linkedRoom, op terminal.CloseOperation, answer terminal.CloseAnswer) {
	current, ok := w.getRoom(ctx, r, target.link)
	if !ok || w.authorize(ctx, target.link, target.generation) != nil {
		return
	}
	result, err := w.roomClose().Answer(ctx, current.SessionID, op, answer)
	if err != nil {
		w.closeFailed(ctx, r, target, err)
		return
	}
	if result.ID != op.ID || result.OwnerID != op.OwnerID || result.SessionID != op.SessionID || result.TerminalID != "" {
		w.closeFailed(ctx, r, target, chatintegrations.ErrCloseTargetChanged)
		return
	}
	w.presentClose(ctx, r, target, result)
}

func (w *worker) finishClose(ctx context.Context, r *room, target linkedRoom, op terminal.CloseOperation) {
	r.output.Stop()
	_, err := chatintegrations.FinishRoomClose(ctx, op.State, func(ctx context.Context) error {
		r.stopPresence()
		w.unpinClosedStatus(ctx, r, target)
		return w.service.deps.Links.DeleteTelegramLink(ctx, target.link, target.generation)
	}, func() { r.deliveryDelay.Store(nil) })
	if err != nil {
		w.showControl(ctx, r, &r.closing.controlView, target, "Pandbox could not confirm the close result. Send /close to check again.")
		return
	}
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(w.owner, op.SessionID)
	}
	w.showControl(ctx, r, &r.closing.controlView, linkedRoom{}, chatintegrations.CloseResultText(op.State, r.closing.paired))
	scopeCtx, stopScope := context.WithTimeout(w.ctx, requestTimeout)
	w.clearLinkCommands(scopeCtx, r.id)
	stopScope()
	r.form, r.closing, r.menu = controlView{}, closeView{}, nil
	w.service.accessEpisodes.Delete(target)
}

func (w *worker) roomClose() chatintegrations.RoomClose {
	deps := w.service.deps
	return chatintegrations.RoomClose{OwnerID: w.owner, Closer: deps.Closer, Operations: deps.CloseOps, Changed: deps.Changed}
}

func (w *worker) closeFailed(ctx context.Context, r *room, target linkedRoom, err error) {
	text := "The sandbox connection is unavailable. The close operation is retained for retry. Send /close to retry."
	switch {
	case errors.Is(err, terminal.ErrConflict), errors.Is(err, chatintegrations.ErrCloseTargetChanged):
		text = "The sandbox changed. Send /close to get a new confirmation."
	case errors.Is(err, terminal.ErrNotFound), errors.Is(err, session.ErrNotFound):
		text = "The sandbox is no longer available. Send /close to refresh its status."
	case errors.Is(err, terminal.ErrInvalidCloseRequest), errors.Is(err, terminal.ErrHeadlessCloseRequired), errors.Is(err, terminal.ErrClosePolicyUnavailable):
		text = "The sandbox close request is invalid. Check its configuration before closing again."
	}
	w.showControl(ctx, r, &r.closing.controlView, target, text)
}

func (w *worker) workspaceChanged() {
	if w.service.deps.Changed != nil {
		w.service.deps.Changed(w.owner)
	}
}
