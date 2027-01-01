package mattermost

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type roomCommand struct {
	word, sandbox string
	slash         bool
}

func parseRoomCommand(p post) roomCommand {
	text := strings.TrimSpace(p.Message)
	slash := strings.HasPrefix(text, "/")
	text = strings.TrimPrefix(text, "/")
	word := strings.ToLower(text)
	if p.RootID == "" && (slash || len(p.FileIDs) == 0) && strings.HasPrefix(word, "connect") {
		if parts := strings.Fields(text); len(parts) == 2 && strings.EqualFold(parts[0], "connect") {
			return roomCommand{word: "connect", sandbox: parts[1], slash: slash}
		}
	}
	return roomCommand{word: word}
}

func commandWord(p post) string {
	return parseRoomCommand(p).word
}

func (w *worker) handleRoomCommand(ctx context.Context, r *room, link Link, p post, command string) bool {
	if p.RootID != "" && command != "model" {
		return false
	}
	switch command {
	case "status":
		w.status(ctx, r, link)
	case "fast":
		if w.allowRoomAction(ctx, r, link) {
			w.say(ctx, r.id, "`fast` is not available for a running conversation.")
		}
	case "model", "messenger":
		if !w.allowRoomAction(ctx, r, link) {
			return true
		}
		generation, err := w.roomGeneration(ctx, r, link)
		if err != nil {
			w.say(ctx, r.id, "Pandbox could not confirm this channel’s room. Send the command again to retry.")
			return true
		}
		if r.closeOperation != "" && r.interaction.active() {
			w.replyToCommand(ctx, p, "A sandbox close is already in progress.")
			return true
		}
		switch command {
		case "model":
			w.openModelCommand(ctx, r, link, generation, p)
		case "messenger":
			r.beginCommand(commandReplyRoot(p), generation)
			w.chooseRoomMessenger(ctx, r, link)
		}
	default:
		return false
	}
	return true
}

func (r *room) beginCommand(root, generation string) {
	r.clearControls()
	r.commandRoot, r.commandGeneration = root, generation
}

func (w *worker) roomGeneration(ctx context.Context, r *room, link Link) (string, error) {
	if link.Instance != w.server || link.ChannelID != r.id || link.ConversationID == "" {
		return "", ErrNoLink
	}
	generation, err := w.service.deps.Links.MattermostLinkGeneration(ctx, link)
	if err == nil && generation == "" {
		err = ErrNoLink
	}
	return generation, err
}

type commandTarget struct {
	post       post
	link       Link
	generation string
}

func priorityCommand(p post, command string) bool {
	return command == "cancel" || command == "close" && p.RootID == ""
}

// Run Cancel and top-level Close outside the ordinary inbox and room lock.
// Pending attachment copies and ordinary input retries cannot delay the request.
func (w *worker) startPriorityCommand(r *room, p post, command string, expected *commandTarget) (<-chan struct{}, bool) {
	done := make(chan struct{})
	if running, exists := r.priorityTasks.LoadOrStore(p.ID, done); exists {
		return running.(chan struct{}), true
	}
	finish := func() {
		r.priorityTasks.Delete(p.ID)
		close(done)
	}
	if !w.launch(func() {
		defer finish()
		ctx, stop := context.WithTimeout(w.ctx, inboundTimeout)
		defer stop()
		allowed, err := w.roomMembership(ctx, r.id, p.UserID)
		if !allowed {
			if accessUnconfirmed(err) {
				w.replyToCommand(ctx, p, "Pandbox could not verify access to this channel. Send the command again to retry.")
			}
			return
		}
		link, err := w.link(ctx, r)
		if errors.Is(err, ErrNoLink) {
			return
		}
		if err != nil {
			w.replyToCommand(ctx, p, "Pandbox could not confirm this channel’s room. Send the command again to retry.")
			return
		}
		generation, err := w.roomGeneration(ctx, r, link)
		if err != nil {
			w.replyToCommand(ctx, p, "Pandbox could not confirm this channel’s room. Send the command again to retry.")
			return
		}
		if expected != nil && (expected.link != link || expected.generation != generation) {
			return
		}
		store, history := w.service.deps.Links.(InputPositions)
		if history && expected == nil {
			current, err := w.currentPost(ctx, p)
			if err != nil || current.ID == "" || commandWord(current) != command || current.CreateAt <= 0 {
				return
			}
			position, err := store.MattermostInputPosition(ctx, link, generation)
			if err != nil || position == nil || position.passed(current) {
				return // let the contiguous reader settle or retry this post
			}
			p = current
		}
		// A duplicate delivery of this source post must not target a new
		// room or turn, even if the channel was rebound in the meantime.
		admitted, full := w.service.commandPosts.Admit(chatintegrations.CommandPostKey{Instance: w.server, Channel: r.id, ID: p.ID}, time.Now())
		if full {
			w.replyToCommand(ctx, p, "Pandbox could not accept this command. Try a new post later.")
		}
		if !admitted {
			return
		}
		snapshot, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
		if err != nil || snapshot.ID != link.ConversationID {
			w.replyToCommand(ctx, p, "Pandbox could not read the room. Send the command again to retry.")
			return
		}
		if history && (snapshot.CreatedAt.IsZero() || !snapshot.CreatedAt.Before(time.UnixMilli(p.CreateAt))) {
			return // the post did not address this room
		}
		target := commandTarget{p, link, generation}
		if command == "cancel" {
			w.cancelTurn(r, target, snapshot)
		} else {
			w.closeRoom(r, target, snapshot)
		}
	}) {
		finish()
	}
	return done, false
}

func (w *worker) checkCommandTarget(ctx context.Context, r *room, target commandTarget) error {
	allowed, err := w.roomMembership(ctx, r.id, target.post.UserID)
	if !allowed {
		if accessUnconfirmed(err) {
			return err
		}
		return errRoomAccessDenied
	}
	generation, err := w.roomGeneration(ctx, r, target.link)
	if errors.Is(err, ErrNoLink) || errors.Is(err, delivery.ErrLinkChanged) || err == nil && generation != target.generation ||
		!w.authorized(target.post.UserID) {
		return errRoomAccessDenied
	}
	return err
}

// An attempt only runs while we can confirm the exact binding. A temporary
// failure to check access defers the next attempt without authorizing it.
func (w *worker) repeatPriorityCommand(r *room, target commandTarget, attempt func(context.Context) bool) {
	for delay := time.Second; w.ctx.Err() == nil; delay = min(2*delay, 5*time.Second) {
		ctx, stop := context.WithTimeout(w.ctx, inboundTimeout)
		err := w.checkCommandTarget(ctx, r, target)
		done := errors.Is(err, errRoomAccessDenied) || err == nil && attempt(ctx)
		stop()
		if done || !wait(w.ctx, delay) {
			return
		}
	}
}

func (w *worker) cancelTurn(r *room, target commandTarget, current conversation.Conversation) {
	p := target.post
	role := conversation.Primary
	if p.RootID != "" {
		ctx, stop := context.WithTimeout(w.ctx, inboundTimeout)
		role = w.readThreadRole(ctx, target.link, target.generation, p.RootID)
		stop()
		if !role.Valid() {
			w.replyToCommand(w.ctx, p, "Pandbox could not verify which agent owns this thread. No turn was canceled.")
			return
		}
	}
	participant := current.Participant(role)
	if participant == nil || participant.TurnID == "" {
		w.replyToCommand(w.ctx, p, "No confirmed current turn to cancel.")
		return
	}
	if _, history := w.service.deps.Links.(InputPositions); history &&
		(participant.TurnStartedAt == nil || !participant.TurnStartedAt.Before(time.UnixMilli(p.CreateAt))) {
		w.replyToCommand(w.ctx, p, "No confirmed current turn to cancel.")
		return
	}
	turn := chatintegrations.CancelTurn{Role: role, TurnID: participant.TurnID}
	request := turn.Request(w.owner, target.link.ConversationID, w.key("cancel", p.ID))
	name := agentDisplayName(participant.Spec)
	w.repeatPriorityCommand(r, target, func(ctx context.Context) bool {
		_, err := w.service.deps.Conversations.RequestOperation(ctx, request)
		if err == nil {
			return true // operation.state is the sole report for an accepted cancellation
		}
		if notice := chatintegrations.CancelRefusal(err, name, current.Paired(), "send `close` as a new top-level message in the channel"); notice != "" {
			w.replyToCommand(w.ctx, p, notice)
			return true
		}
		return false
	})
}

func (w *worker) closeRoom(r *room, target commandTarget, current conversation.Conversation) {
	if current.SessionID == "" {
		what := "the conversation"
		if current.Paired() {
			what = "the pair"
		}
		w.replyToCommand(w.ctx, target.post, "Nothing to close yet: "+what+" is still being created. When it is ready, send `close` again as a new top-level message in the channel.")
		return
	}
	key := w.key("close", target.post.ID)
	var op terminal.CloseOperation
	w.repeatPriorityCommand(r, target, func(ctx context.Context) bool {
		next, err := w.roomClose().BeginAuthorized(ctx, current.SessionID, key, func(ctx context.Context) error {
			return w.checkCommandTarget(ctx, r, target)
		})
		if err == nil {
			op = next
			return true
		}
		if errors.Is(err, errRoomAccessDenied) {
			return true
		}
		if notice := closeRequestRefusal(err); notice != "" {
			w.replyToCommand(w.ctx, target.post, notice)
			return true
		}
		return false
	})
	if op.ID == "" {
		return
	}

	// Only presentation needs the room lock. The close request has already
	// reached V1 even if unrelated input still holds the lock.
	r.mu.Lock()
	defer r.mu.Unlock()
	viewCtx, end := context.WithTimeout(w.ctx, inboundTimeout)
	defer end()
	if w.checkCommandTarget(viewCtx, r, target) != nil || op.OwnerID != w.owner || op.SessionID != current.SessionID || op.TerminalID != "" {
		return
	}
	if r.closeOperation != op.ID || r.commandGeneration != target.generation {
		r.beginCommand("", target.generation)
	}
	// A second Close may read an older state while this room displays a
	// newer step. Refresh by operation ID before updating that same post.
	if r.closeOperation == op.ID {
		if latest, err := w.service.deps.CloseOps.LoadTabClose(viewCtx, op.ID); err == nil {
			op = latest
		} else {
			return
		}
	}
	w.presentClose(viewCtx, r, target.link, op, current.Paired())
}

func closeRequestRefusal(err error) string {
	switch {
	case errors.Is(err, terminal.ErrConflict), errors.Is(err, chatintegrations.ErrCloseTargetChanged):
		return "The sandbox changed. Close it again to get a new confirmation."
	case errors.Is(err, terminal.ErrNotFound), errors.Is(err, session.ErrNotFound):
		return "The sandbox is no longer available. Close it again to refresh its status."
	case errors.Is(err, terminal.ErrInvalidCloseRequest), errors.Is(err, terminal.ErrHeadlessCloseRequired), errors.Is(err, terminal.ErrClosePolicyUnavailable):
		return "The sandbox close request is invalid. Check its configuration before closing again."
	default:
		return ""
	}
}

func (w *worker) replyToCommand(ctx context.Context, source post, message string) {
	if !w.authorized(source.UserID) {
		return
	}
	if _, err := w.client.createPost(ctx, post{ChannelID: source.ChannelID, RootID: commandReplyRoot(source), Message: message}); err != nil && ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not post Mattermost command result")
	}
}

func commandReplyRoot(source post) string {
	if source.RootID == "" {
		return source.ID
	}
	return source.RootID
}

func (w *worker) openModelCommand(ctx context.Context, r *room, link Link, generation string, p post) {
	current, valid := w.roomSnapshot(ctx, r, link)
	if !valid {
		return
	}
	role := conversation.Primary
	if p.RootID != "" {
		role = w.readThreadRole(ctx, link, generation, p.RootID)
		if !role.Valid() {
			w.replyToCommand(ctx, p, "This thread has no known participant. Send `model` in a participant's thread or at channel level for the primary.")
			return
		}
	}
	participant := current.Participant(role)
	switch {
	case current.Status == conversation.StatusProvisioning:
		w.replyToCommand(ctx, p, "The conversation is still being prepared. Send `model` when it is active.")
	case current.Status != conversation.StatusActive:
		w.replyToCommand(ctx, p, "The conversation is no longer active.")
	case participant == nil:
		w.replyToCommand(ctx, p, "The participant is no longer in this conversation.")
	case participant.Spec.Kind != agents.Codex:
		w.replyToCommand(ctx, p, "Changing the model and reasoning effort is available for Codex participants only.")
	default:
		r.beginCommand(commandReplyRoot(p), generation)
		if w.ensurePost(ctx, r, "Opening model selection…", nil) {
			w.showRoomModel(ctx, r, link, *participant, conversation.ModelEffort{Model: participant.Spec.Model, Effort: participant.Spec.Effort})
		}
	}
}
