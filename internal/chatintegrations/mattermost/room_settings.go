package mattermost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Interactive answers use the exact link generation that opened the form.
func (w *worker) roomChoice(r *room, expected Link, label string, run func(context.Context, string)) choice {
	generation := r.commandGeneration
	return choice{label, func(ctx context.Context, action string) {
		if w.allowRoomCommandAction(ctx, r, expected, generation) {
			run(ctx, action)
		}
	}}
}

func (w *worker) allowRoomCommandAction(ctx context.Context, r *room, expected Link, generation string) bool {
	if !w.allowRoomAction(ctx, r, expected) {
		return false
	}
	if expected == (Link{}) {
		return true // the New wizard is intentionally unlinked
	}
	current, err := w.roomGeneration(ctx, r, expected)
	if err == nil && current == generation {
		return true
	}
	w.say(ctx, r.id, "This channel’s room could not be confirmed. Send the command again.")
	return false
}

func (w *worker) allowRoomAction(ctx context.Context, r *room, expected Link) bool {
	if !w.checkRoomControlsAccess(ctx, r) {
		return false
	}
	current, confirmed := w.readRoomControlsLink(ctx, r)
	if !confirmed {
		return false
	}
	if current == expected {
		return true
	}
	w.say(ctx, r.id, "This channel’s room has changed. Send the command again.")
	return false
}

func (w *worker) checkRoomControlsAccess(ctx context.Context, r *room) bool {
	if err := w.checkRoomAccess(ctx, r); err != nil {
		if errors.Is(err, errRoomAccessUnconfirmed) {
			w.say(ctx, r.id, "Pandbox could not verify access to this channel. Send the command again to retry.")
		}
		return false
	}
	return true
}

func (w *worker) readRoomControlsLink(ctx context.Context, r *room) (Link, bool) {
	current, err := w.link(ctx, r)
	switch {
	case err == nil:
		return current, true
	case errors.Is(err, ErrNoLink):
		return Link{}, true
	default:
		w.say(ctx, r.id, "Pandbox could not confirm this channel’s room. Send the command again to retry.")
		return Link{}, false
	}
}

func (w *worker) showRoomModel(ctx context.Context, r *room, link Link, participant conversation.Participant, wanted conversation.ModelEffort) {
	agent, _ := agents.Lookup(agents.Codex)
	models := controlGroup{text: "Model"}
	efforts := controlGroup{text: "Reasoning effort"}
	modelLabel, effortLabel := wanted.Model, wanted.Effort
	var validModel, validEffort bool
	for _, model := range agent.Models {
		if !model.SupportsEffort {
			continue
		}
		label := agent.Label + " · " + model.Label
		if model.ID == wanted.Model {
			modelLabel, validModel = model.Label, true
			label = "✓ " + label
		}
		models.choices = append(models.choices, w.roomChoice(r, link, label, func(ctx context.Context, _ string) {
			w.showRoomModel(ctx, r, link, participant, conversation.ModelEffort{Model: model.ID, Effort: wanted.Effort})
		}))
	}
	for _, effort := range agent.Efforts {
		label := effort.Label
		if effort.ID == wanted.Effort {
			effortLabel, validEffort = effort.Label, true
			label = "✓ " + label
		}
		efforts.choices = append(efforts.choices, w.roomChoice(r, link, label, func(ctx context.Context, _ string) {
			w.showRoomModel(ctx, r, link, participant, conversation.ModelEffort{Model: wanted.Model, Effort: effort.ID})
		}))
	}
	role := strings.ToLower(roleLabel(participant.Role))
	label := agent.Label + " · " + modelLabel
	if effortLabel != "" {
		label += " · " + effortLabel
	}
	message := fmt.Sprintf("Model for the %s · %s", role, label)
	groups := []controlGroup{models, efforts}
	if validModel && validEffort {
		request := conversation.SelectionChangeRequest{
			OwnerID: w.owner, ConversationID: link.ConversationID, Role: participant.Role,
			Model: wanted.Model, Effort: wanted.Effort,
			Expected: conversation.ModelEffort{Model: participant.Spec.Model, Effort: participant.Spec.Effort},
		}
		groups = append(groups, controlGroup{selected: "Confirm", choices: []choice{
			w.roomChoice(r, link, "Confirm", func(ctx context.Context, _ string) {
				w.saveRoomSelection(ctx, r, link, request, label, role)
			}),
		}})
	}
	w.publishControls(ctx, r, message, true, groups...)
}

func (w *worker) saveRoomSelection(ctx context.Context, r *room, link Link, request conversation.SelectionChangeRequest, label, role string) {
	const saving = "Saving the model and reasoning effort… If this message stays here, send `model` to check the current selection."
	if w.showCommand(ctx, r, saving) == nil {
		return
	}
	generation := r.commandGeneration
	var result conversation.SelectionChangeResult
	var err error
	for attempt := 0; ; attempt++ {
		result, err = w.service.deps.Conversations.ChangeParticipantSelection(ctx, request)
		if attempt == 2 || chatintegrations.SelectionRefusalCode(err) != "checking_background_work" || !wait(ctx, time.Second) {
			break
		}
		if !w.allowRoomCommandAction(ctx, r, link, generation) {
			return
		}
	}
	notice := "This model and reasoning effort are already selected."
	switch {
	case err != nil:
		notice = chatintegrations.ModelChangeRefusal(err, "`model`")
	case result.Changed:
		r.presence.refresh()
		notice = fmt.Sprintf("Saved %s for the %s. It takes effect with the participant's next message.", label, role)
	}
	w.showCommand(ctx, r, notice)
	r.clearControls()
}

func (w *worker) chooseRoomMessenger(ctx context.Context, r *room, link Link) {
	current, valid := w.roomSnapshot(ctx, r, link)
	if !valid {
		return
	}
	if current.PublicStatus() != string(conversation.StatusActive) {
		w.say(ctx, r.id, "Messenger can be switched while the conversation is active.")
		return
	}
	if current.Messenger == conversation.MessengerUnsupported {
		w.say(ctx, r.id, "The sandbox runtime does not support Messenger.")
		return
	}
	sandbox, err := w.service.deps.Sandboxes.Get(ctx, w.owner, current.SessionID)
	if err != nil {
		w.say(ctx, r.id, "Pandbox could not read the sandbox’s Messenger settings. Send `messenger` to try again.")
		return
	}
	expected := sandbox.MessengerMode()
	target := session.MessengerAll
	switch expected {
	case session.MessengerProject:
	case session.MessengerAll:
		target = session.MessengerProject
		if !session.ValidMessengerCreate(false, string(target), sandbox.RepositoryID) {
			w.say(ctx, r.id, "This project requires a repository. Messenger is still set to All.")
			return
		}
	default:
		w.say(ctx, r.id, "Messenger is off. This command switches a room between All and This project.")
		return
	}
	if !w.ensurePost(ctx, r, "Opening Messenger settings…", nil) {
		return
	}
	label := "Switch to " + wizardMessengerLabel(target)
	change := w.roomChoice(r, link, label, func(ctx context.Context, _ string) {
		w.saveRoomMessenger(ctx, r, link, target, expected)
	})
	const saving = "Saving Messenger settings… If this message stays here, send `messenger` to check the current position."
	w.publishControls(ctx, r, "Messenger is set to **"+wizardMessengerLabel(expected)+"**.", true,
		controlGroup{selected: label, choices: []choice{change}, pendingMessage: saving})
}

func (w *worker) saveRoomMessenger(ctx context.Context, r *room, link Link, target, expected session.MessengerMode) {
	result, err := w.service.deps.Conversations.ChangeMessenger(ctx, w.owner, link.ConversationID, target, expected)
	var notice string
	switch {
	case err != nil:
		notice = roomMessengerError(err)
	case result.Changed:
		notice = "Messenger is now set to **" + wizardMessengerLabel(result.Mode) + "**."
	default:
		notice = "Messenger is already set to **" + wizardMessengerLabel(result.Mode) + "**."
	}
	w.showCommand(ctx, r, notice)
	r.clearControls()
}

func roomMessengerError(err error) string {
	switch chatintegrations.SelectionRefusalCode(err) {
	case "conversation_stopped":
		return "This conversation is no longer open."
	case "conversation_not_active":
		return "Messenger can be switched while the conversation is active."
	case "messenger_unsupported":
		return "The sandbox runtime does not support Messenger."
	case "messenger_unavailable":
		return "Messenger is off. This command switches a room between All and This project."
	case "messenger_repository_required":
		return "This project requires a repository. Messenger is still set to All."
	case "messenger_stale":
		return "Messenger changed since this choice opened. Send `messenger` for the current position."
	default:
		return "Pandbox could not confirm the Messenger position. Send `messenger` to read it again."
	}
}
