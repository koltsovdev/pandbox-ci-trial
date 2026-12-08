package telegram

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

func (w *worker) openRoomModel(ctx context.Context, r *room, target linkedRoom, role conversation.Role) {
	current, ok := w.getRoom(ctx, r, target.link)
	if !ok {
		return
	}
	participant := current.Participant(role)
	switch {
	case current.Status == conversation.StatusProvisioning:
		command := "/model"
		if role == conversation.Peer {
			command = "/model_peer"
		}
		w.say(ctx, r, "The conversation is still being prepared. Send "+command+" when it is active.")
	case current.Status != conversation.StatusActive:
		w.say(ctx, r, "The conversation is no longer active.")
	case participant == nil:
		w.say(ctx, r, roleName(role)+" is not a participant in this conversation.")
	case participant.Spec.Kind != agents.Codex:
		w.say(ctx, r, roleName(role)+" is not a Codex participant. Changing the model and effort is available for Codex only."+peerCommandHint(current, role, "model"))
	default:
		r.form = controlView{target: target}
		w.chooseRoomModel(ctx, r, target, *participant)
	}
}

func (w *worker) chooseRoomModel(ctx context.Context, r *room, target linkedRoom, participant conversation.Participant) {
	agent, _ := agents.Lookup(agents.Codex)
	var choices []choice
	for _, model := range agent.Models {
		if model.SupportsEffort {
			choices = append(choices, choice{model.Label, func(ctx context.Context, _ string) {
				w.chooseRoomEffort(ctx, r, target, participant, agent, model)
			}})
		}
	}
	text := roleName(participant.Role) + " · " + wizardAgentLabel(participant.Spec) + "\n\nChoose a model."
	w.showControl(ctx, r, &r.form, target, text, choices...)
}

func (w *worker) chooseRoomEffort(ctx context.Context, r *room, target linkedRoom, participant conversation.Participant, agent agents.Agent, model agents.Model) {
	var choices []choice
	for _, effort := range agent.Efforts {
		choices = append(choices, choice{effort.Label, func(ctx context.Context, _ string) {
			request := conversation.SelectionChangeRequest{
				OwnerID: w.owner, ConversationID: target.link.ConversationID, Role: participant.Role,
				Model: model.ID, Effort: effort.ID,
				Expected: conversation.ModelEffort{Model: participant.Spec.Model, Effort: participant.Spec.Effort},
			}
			text := fmt.Sprintf("Set %s to %s · %s?", roleName(participant.Role), model.Label, effort.Label)
			w.showControl(ctx, r, &r.form, target, text, choice{"Save", func(ctx context.Context, _ string) {
				w.saveRoomSelection(ctx, r, target, request)
			}}, choice{"Back", func(ctx context.Context, _ string) {
				w.chooseRoomModel(ctx, r, target, participant)
			}})
		}})
	}
	text := roleName(participant.Role) + " · " + model.Label + "\n\nChoose the reasoning effort."
	w.showControl(ctx, r, &r.form, target, text, choices...)
}

func (w *worker) saveRoomSelection(ctx context.Context, r *room, target linkedRoom, request conversation.SelectionChangeRequest) {
	command := "/model"
	if request.Role == conversation.Peer {
		command = "/model_peer"
	}
	saving := "Saving the model and reasoning effort… If this message stays here, send " + command + " to check the current selection."
	if !w.showControl(ctx, r, &r.form, target, saving) {
		return
	}
	var result conversation.SelectionChangeResult
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if w.authorize(ctx, target.link, target.generation) != nil {
			return
		}
		result, err = w.service.deps.Conversations.ChangeParticipantSelection(ctx, request)
		if chatintegrations.SelectionRefusalCode(err) != "checking_background_work" || attempt == 2 || !wait(ctx, time.Second) {
			break
		}
	}
	notice := "This model and reasoning effort are already selected."
	switch {
	case err != nil:
		notice = chatintegrations.ModelChangeRefusal(err, command)
	case result.Changed:
		r.presence.refresh()
		spec := conversation.AgentSpec{Kind: agents.Codex, Model: request.Model, Effort: request.Effort}
		notice = fmt.Sprintf("Saved %s for the %s. It takes effect with the participant's next message.",
			wizardAgentLabel(spec), strings.ToLower(roleName(request.Role)))
	}
	w.showControl(ctx, r, &r.form, target, notice)
}

func (w *worker) chooseRoomMessenger(ctx context.Context, r *room, target linkedRoom, notice string) {
	current, ok := w.getRoom(ctx, r, target.link)
	if !ok {
		return
	}
	text := "Messenger"
	if notice != "" {
		text += "\n\n" + notice
	}
	if w.service.deps.Sandboxes == nil {
		w.showControl(ctx, r, &r.form, target, text+"\n\nPandbox could not read the sandbox’s Messenger settings.")
		return
	}
	sandbox, err := w.service.deps.Sandboxes.Get(ctx, w.owner, current.SessionID)
	if err != nil {
		w.showControl(ctx, r, &r.form, target, text+"\n\nPandbox could not read the sandbox’s Messenger settings.")
		return
	}
	expected := sandbox.MessengerMode()
	text += "\n\nCurrent · " + wizardMessengerLabel(expected)
	switch {
	case !expected.Enabled():
		text += "\n\nMessenger was disabled when this room was created."
	case current.Messenger == conversation.MessengerUnsupported:
		text += "\n\nThe sandbox runtime does not support Messenger."
	case current.PublicStatus() != string(conversation.StatusActive):
		text += "\n\nThis room is no longer active."
	case expected == session.MessengerAll && !session.ValidMessengerCreate(false, string(session.MessengerProject), sandbox.RepositoryID):
		text += "\n\nThis project requires a repository."
	default:
		mode := session.MessengerAll
		if expected == session.MessengerAll {
			mode = session.MessengerProject
		}
		w.showControl(ctx, r, &r.form, target, text, choice{"Switch to " + wizardMessengerLabel(mode), func(ctx context.Context, _ string) {
			w.saveRoomMessenger(ctx, r, target, mode, expected)
		}})
		return
	}
	w.showControl(ctx, r, &r.form, target, text)
}

func (w *worker) saveRoomMessenger(ctx context.Context, r *room, target linkedRoom, mode, expected session.MessengerMode) {
	result, err := w.service.deps.Conversations.ChangeMessenger(ctx, w.owner, target.link.ConversationID, mode, expected)
	notice := "Messenger saved."
	switch {
	case err != nil:
		notice = roomSettingsNotice(err, "Pandbox could not confirm the Messenger change.")
	case !result.Changed:
		notice = "Messenger is already set to this mode."
	}
	w.chooseRoomMessenger(ctx, r, target, notice)
}

func roomSettingsNotice(err error, fallback string) string {
	var refusal *conversation.SelectionChangeRefusal
	if errors.As(err, &refusal) && refusal.Message != "" {
		return refusal.Message + "."
	}
	return fallback
}
