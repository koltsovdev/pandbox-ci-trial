package mattermost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func (w *worker) roomSnapshot(ctx context.Context, r *room, link Link) (conversation.Conversation, bool) {
	current, confirmed := w.readRoomControlsLink(ctx, r)
	if !confirmed {
		return conversation.Conversation{}, false
	}
	if current != link {
		w.say(ctx, r.id, "This channel’s room has changed. Send the command again.")
		return conversation.Conversation{}, false
	}
	snapshot, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || snapshot.ID != link.ConversationID {
		w.say(ctx, r.id, "Pandbox could not read the room. Send the command again to retry.")
		return conversation.Conversation{}, false
	}
	return snapshot, true
}

func (w *worker) status(ctx context.Context, r *room, link Link) bool {
	if !w.allowRoomAction(ctx, r, link) {
		return false
	}
	snapshot, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || snapshot.ID != link.ConversationID {
		w.say(ctx, r.id, "Pandbox did not answer; conversation status is unavailable. Try `status` again.")
		return false
	}
	sandboxName := ""
	if snapshot.SessionID != "" && w.service.deps.Sandboxes != nil {
		if sandbox, err := w.service.deps.Sandboxes.Get(ctx, w.owner, snapshot.SessionID); err == nil &&
			sandbox.DisplayIdentity != nil && sandbox.DisplayIdentity.Name != "" {
			sandboxName = sandbox.DisplayIdentity.Name
		}
	}
	cards := statusCards(snapshot.Snapshot(), sandboxName, time.Now())
	if len(cards) == 0 {
		w.say(ctx, r.id, "Pandbox did not answer; conversation status is unavailable. Try `status` again.")
		return false
	}
	if recovery := r.outputRecovery.Load(); recovery != nil && recovery.link == link {
		generation, err := w.roomGeneration(ctx, r, link)
		if err == nil && generation == recovery.generation {
			if episode := recovery.access.Load(); episode != nil {
				cards[0].addField("Chat delivery", "Chat delivery is paused: "+string(episode.reason)+". Output is saved and will be delivered when access is restored.", false)
			} else if blocked := recovery.blocked.Load(); blocked != nil {
				cards[0].addField("Chat delivery", fmt.Sprintf("Chat delivery is delayed at conversation event %d (%s). Later output is waiting.", blocked.seq, blocked.class), false)
			}
		}
	}
	if _, err := w.client.createPost(ctx, post{ChannelID: r.id, Props: map[string]any{"attachments": cards}}); err != nil {
		w.service.deps.Logger.Warn("could not post Mattermost room status")
		return false
	}
	return true
}

func (w *worker) presentClose(ctx context.Context, r *room, link Link, op terminal.CloseOperation, paired bool) {
	r.closeOperation = op.ID
	switch op.State {
	case terminal.CloseStopping, terminal.CloseClosing, terminal.CloseDeleting:
		if r.interaction.active() && len(r.interaction.choices) == 0 {
			return // the current post already has a watcher
		}
		message := "Close request received. Checking Sandbox…"
		if op.State == terminal.CloseDeleting {
			message = "Closing Sandbox; waiting for confirmed cleanup."
		}
		if view := w.showCommand(ctx, r, message); view != nil {
			w.launch(func() { w.watchClose(r, link, op, view, paired) })
		}
	case terminal.CloseQuestion:
		w.askClose(ctx, r, link, op)
	case terminal.CloseKept, terminal.CloseDeleted, terminal.CloseClosed:
		_, err := chatintegrations.FinishRoomClose(ctx, op.State, func(ctx context.Context) error {
			return w.unlinkClosedRoom(ctx, r, link, r.commandGeneration)
		}, func() {
			r.stopPresence()
			r.output.Stop()
			w.clearOutputRecovery(r)
			w.service.partnerPosts.Delete(link)
		})
		if err != nil {
			// The watcher exits here. Retain the operation for a repeated close.
			r.interaction = nil
			w.say(ctx, r.id, "Pandbox could not confirm the close result. Send `close` to check again.")
			return
		}
		if changed := w.service.deps.ConversationChanged; changed != nil {
			changed(w.owner, op.SessionID)
		}
		w.showCommand(ctx, r, chatintegrations.CloseResultText(op.State, paired))
		r.clearControls()
	case terminal.CloseFailed:
		w.showCommand(ctx, r, "This step could not be completed. Send `close` to retry this step.")
		r.clearControls()
	default:
		w.closeUnavailable(ctx, r)
		r.clearControls()
	}
}

func (w *worker) watchClose(r *room, link Link, op terminal.CloseOperation, view *interaction, paired bool) {
	for wait(w.ctx, 2*time.Second) {
		ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
		current, err := w.service.deps.CloseOps.LoadTabClose(ctx, op.ID)
		r.mu.Lock()
		same := r.interaction == view && r.closeOperation == op.ID
		ready := err == nil && ctx.Err() == nil && !current.State.Pending() && current.ID == op.ID &&
			current.OwnerID == op.OwnerID && current.SessionID == op.SessionID && current.TerminalID == ""
		if same && ready {
			access := w.checkRoomAccess(ctx, r)
			if access == nil {
				generation, err := w.roomGeneration(ctx, r, link)
				if err == nil && generation == r.commandGeneration {
					w.presentClose(ctx, r, link, current, paired)
					same = false
				} else if errors.Is(err, ErrNoLink) || errors.Is(err, delivery.ErrLinkChanged) || err == nil {
					r.clearControls()
					same = false
				}
			} else if errors.Is(access, errRoomAccessDenied) {
				same = false
			}
		}
		r.mu.Unlock()
		cancel()
		if !same {
			return
		}
	}
}

func (w *worker) askClose(ctx context.Context, r *room, link Link, op terminal.CloseOperation) {
	text := op.Question
	if text == "" {
		text = "The room has stopped. Keep the sandbox or delete it?"
	}
	if op.InspectionUnavailable {
		text += "\nUnsaved work could not be inspected."
	}
	if report := op.Report; report != nil {
		text += fmt.Sprintf("\nChanged files: %d; local commits: %d; stashes: %d; active executions: %d.",
			len(report.ModifiedFiles)+len(report.UntrackedFiles)+len(report.IgnoredFiles), len(report.LocalCommits),
			len(report.Stashes), report.ActiveExecutions)
	}
	var choices []choice
	for _, answer := range op.Answers {
		var label string
		switch answer {
		case terminal.AnswerKeep:
			label = "Keep Sandbox"
		case terminal.AnswerDelete:
			label = "Delete Sandbox"
		case terminal.AnswerDeleteAndRemember:
			label = "Delete and remember"
		default:
			continue
		}
		choices = append(choices, w.roomChoice(r, link, label, func(ctx context.Context, _ string) {
			w.answerClose(ctx, r, link, op, answer)
		}))
	}
	w.showCommand(ctx, r, text, choices...)
}

func (w *worker) answerClose(ctx context.Context, r *room, link Link, op terminal.CloseOperation, answer terminal.CloseAnswer) {
	snapshot, valid := w.roomSnapshot(ctx, r, link)
	if !valid {
		return
	}
	result, err := w.roomClose().Answer(ctx, snapshot.SessionID, op, answer)
	switch notice := closeRequestRefusal(err); {
	case notice != "":
		w.showCommand(ctx, r, notice)
		// A refusal notice does not own a close watcher. Let another
		// close command resume the operation on this same post.
		r.interaction = nil
	case err != nil:
		w.closeUnavailable(ctx, r)
	default:
		w.presentClose(ctx, r, link, result, snapshot.Paired())
	}
}

func (w *worker) closeUnavailable(ctx context.Context, r *room) {
	w.say(ctx, r.id, "The sandbox connection is unavailable. The close operation is retained for retry. Send `close` to retry.")
}

func (w *worker) roomClose() chatintegrations.RoomClose {
	deps := w.service.deps
	return chatintegrations.RoomClose{OwnerID: w.owner, Closer: deps.Closer, Operations: deps.CloseOps, Changed: deps.Changed}
}
