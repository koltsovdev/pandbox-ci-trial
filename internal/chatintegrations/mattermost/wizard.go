package mattermost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	wizardRepositoryPageSize = 10
	wizardFullAccess         = true
)

type wizard struct {
	profile        environment.Profile
	releaseID      string
	repository     string
	repoLabel      string
	repoPage       wizardRepositoryPage
	pair           bool
	primary        conversation.AgentSpec
	peer           conversation.AgentSpec
	messenger      session.MessengerMode
	shownMessenger wizardMessengerChoice
	recent         *wizardRecentChoice
	fullAccess     bool
}

func (w *worker) showWizardStep(ctx context.Context, r *room, draft wizard, text string, choices ...choice) {
	w.setWizardView(ctx, r, makeWizardView(wizardSelection(draft), wizardStep(draft, text, choices)), false)
}

func wizardStep(draft wizard, text string, choices []choice) controlGroup {
	header := "**New conversation** (experimental): one agent in a Sandbox."
	if draft.pair {
		header = "**New pair** (experimental): a primary agent that changes files and a read-only peer that reviews and argues."
	}
	text = header + "\n" + text
	if draft.messenger.Enabled() {
		text += "\nMessenger: " + wizardMessengerLabel(draft.messenger)
	}
	return controlGroup{text: text, choices: choices}
}

func wizardSelection(draft wizard) any {
	return struct {
		Profile, Repository string
		Revision            int64
		Primary, Peer       conversation.AgentSpec
		Messenger           session.MessengerMode
		Pair                bool
	}{draft.profile.ID, draft.repository, draft.profile.Revision, draft.primary, draft.peer, draft.messenger, draft.pair}
}

func wizardHasAgent(profile environment.Profile, agent agents.Agent) bool {
	_, release := profile.Admit(time.Now())
	return release != nil && slices.ContainsFunc(release.Tools, func(tool environment.Tool) bool { return tool.ID == agent.ToolID })
}

func wizardAgentAvailable(profile environment.Profile, status integrations.Status, agent agents.Agent) bool {
	available, _ := status.AgentLaunch(agent.Kind)
	return available && wizardHasAgent(profile, agent)
}

func (w *worker) chooseWizardModel(ctx context.Context, r *room, draft wizard, role conversation.Role) {
	w.showWizardModels(ctx, r, draft, role, "")
}

func (w *worker) showWizardModels(ctx context.Context, r *room, draft wizard, role conversation.Role, notice string) {
	status, err := w.service.deps.Integrations(ctx, w.owner)
	var lines []string
	roleName := "agent"
	if role == conversation.Peer {
		roleName = "peer (read-only)"
		lines = append(lines, "Primary: **"+publicAgentName(draft.primary)+"**")
	} else if draft.pair {
		roleName = "primary agent (changes files)"
	}
	lines = append(lines, "Choose the model of the "+roleName+":")
	var options []choice
	if err == nil {
		for _, agent := range chatintegrations.ReadyAgents(draft.profile, status) {
			for _, model := range agent.Models {
				options = append(options, choice{agent.Label + " · " + model.Label, func(ctx context.Context, action string) {
					spec := conversation.AgentSpec{Kind: agent.Kind, Model: model.ID}
					if !model.SupportsEffort {
						w.selectWizardAgent(ctx, r, draft, role, spec, action)
						return
					}
					w.chooseWizardEffort(ctx, r, draft, role, agent, model, spec)
				}})
			}
		}
	}
	if len(options) == 0 {
		if err != nil {
			lines = append(lines, "Pandbox could not check agent availability.")
		} else {
			lines = append(lines, "No agent in this profile is connected and ready to launch. Check Integrations in Pandbox.")
		}
		options = append(options, choice{"Retry", func(ctx context.Context, _ string) {
			w.chooseWizardModel(ctx, r, draft, role)
		}})
	}
	if notice != "" {
		lines = append(lines, notice)
	}
	key := struct {
		Selection any
		Role      conversation.Role
	}{wizardSelection(draft), role}
	w.setWizardView(ctx, r, makeWizardView(key, wizardStep(draft, strings.Join(lines, "\n"), options)), false)
}

func (w *worker) chooseWizardEffort(ctx context.Context, r *room, draft wizard, role conversation.Role, agent agents.Agent, model agents.Model, spec conversation.AgentSpec) {
	options := make([]choice, 0, len(agent.Efforts))
	for _, effort := range agent.Efforts {
		selection := spec
		selection.Effort = effort.ID
		options = append(options, choice{effort.Label, func(ctx context.Context, action string) {
			w.selectWizardAgent(ctx, r, draft, role, selection, action)
		}})
	}
	w.showWizardStep(ctx, r, draft, "Model: **"+agent.Label+" · "+model.Label+"**\nChoose reasoning effort:", options...)
}

func (w *worker) selectWizardAgent(ctx context.Context, r *room, draft wizard, role conversation.Role, spec conversation.AgentSpec, action string) {
	if role == conversation.Peer {
		draft.peer = spec
	} else {
		draft.primary = spec
		if draft.pair {
			w.chooseWizardModel(ctx, r, draft, conversation.Peer)
			return
		}
	}
	w.createRoom(ctx, r, draft, action)
}

func wizardMessengerLabel(mode session.MessengerMode) string {
	if mode == session.MessengerProject {
		return "this project"
	}
	return string(mode)
}

func (w *worker) createRoom(ctx context.Context, r *room, draft wizard, actionID string) {
	var view *wizardView
	if r.wizard != nil {
		view = r.wizard.view
	}
	w.createRoomFromView(ctx, r, draft, actionID, view)
}

func (w *worker) openOrRecoverWizard(ctx context.Context, r *room) {
	if store, ok := w.service.deps.Links.(CreatedRooms); ok {
		if linked, err := w.recoverChannelCreation(ctx, r, store); linked || err != nil {
			if err != nil && !errors.Is(err, errRoomAccessDenied) {
				w.say(ctx, r.id, "Pandbox could not confirm this channel’s room. Send `new` to check again.")
			}
			return
		}
	}
	w.openWizard(ctx, r)
}

func (w *worker) createRoomFromView(ctx context.Context, r *room, draft wizard, actionID string, view *wizardView) {
	r.pauseWizardObservation()
	defer r.pauseWizardObservation()
	if recent := draft.recent; recent != nil {
		var allowed bool
		draft, allowed = w.recheckWizardRecent(ctx, r, recent)
		if !allowed {
			return
		}
	}
	if !w.allowRoomAction(ctx, r, Link{}) {
		return
	}
	store, recoverable := w.service.deps.Links.(CreatedRooms)
	if recoverable {
		if linked, err := w.recoverChannelCreation(ctx, r, store); linked || err != nil {
			if err != nil && !errors.Is(err, errRoomAccessDenied) {
				w.say(ctx, r.id, "Pandbox could not confirm this channel’s room. Send `new` to check again.")
				r.clearControls()
			}
			return
		}
	}
	if draft.recent == nil {
		var allowed bool
		draft, allowed = w.recheckWizardSelection(ctx, r, draft)
		if !allowed {
			return
		}
		draft.releaseID = ""
	}
	participants := []conversation.CreateParticipant{{Role: conversation.Primary, Agent: draft.primary}}
	if draft.pair {
		participants = append(participants, conversation.CreateParticipant{Role: conversation.Peer, Agent: draft.peer})
	}
	req := conversation.CreateRequest{
		OwnerID: w.owner, IdempotencyKey: w.key("create", actionID), ProfileID: draft.profile.ID,
		ProfileRevision: draft.profile.Revision, ReleaseID: draft.releaseID, RepositoryID: draft.repository,
		AgentFullAccess: draft.fullAccess, Messenger: draft.messenger == session.MessengerAll,
	}
	if draft.messenger == session.MessengerProject {
		req.MessengerScope = string(draft.messenger)
	}
	if err := req.SetParticipants(participants); err != nil {
		w.showWizardModels(ctx, r, draft, conversation.Primary, "The selected agents are invalid. Choose again.")
		return
	}
	if recoverable {
		origin, err := w.prepareCreateOrigin(ctx, r)
		if err != nil {
			if !errors.Is(err, errRoomAccessDenied) {
				w.say(ctx, r.id, "Pandbox could not read the channel before creating the room. Send `new` to try again.")
				r.clearControls()
			}
			return
		}
		req.MattermostOrigin = origin
	}
	kind := "conversation"
	if draft.pair {
		kind = "pair"
	}
	w.show(ctx, r, fmt.Sprintf("Creating the %s: %s", kind, wizardSummary(draft)), true)
	r.interaction = nil
	created, err := w.service.deps.Conversations.Create(ctx, req)
	if err != nil {
		resultCtx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
		defer cancel()
		if errors.Is(err, conversation.ErrMattermostAttachRefused) {
			w.showCreateAttachRefusal(resultCtx, r, created.SessionID)
			return
		}
		var failed *session.ProvisioningError
		if errors.As(err, &failed) && failed.Session.Provisioning != nil &&
			failed.Session.Provisioning.ReasonCode == appRuntime.GitLabRateLimitExhaustedReason {
			w.say(resultCtx, r.id, session.GitLabRateLimitFailureMessage)
			r.clearControls()
			return
		}
		if created.ID == "" && w.recoverWizardCreate(resultCtx, r, draft, view, actionID, err) {
			return
		}
		name := chatintegrations.LookupRoomName(resultCtx, w.service.deps.Sandboxes, w.owner, created.SessionID)
		w.say(resultCtx, r.id, "Pandbox could not confirm creation of "+name+". Check Pandbox before starting New again.")
		r.clearControls()
		return
	}
	if recoverable {
		if err := w.attachCreatedRoom(ctx, r, store, created); err != nil {
			if errors.Is(err, conversation.ErrMattermostAttachRefused) {
				w.showCreateAttachRefusal(w.ctx, r, created.SessionID)
			} else if !errors.Is(err, errRoomAccessDenied) {
				name := chatintegrations.LookupRoomName(w.ctx, w.service.deps.Sandboxes, w.owner, created.SessionID)
				w.say(w.ctx, r.id, "Pandbox accepted "+name+" but could not confirm its channel link. Send `new` to check again.")
				r.clearControls()
			}
			return
		}
		w.finishRoomPresentation(ctx, r, created)
		return
	}
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: created.ID}
	if err := w.service.deps.Links.InsertMattermostLinkAt(ctx, link, created.EventSeq); err != nil {
		resultCtx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
		defer cancel()
		current, readErr := w.link(resultCtx, r)
		if readErr != nil || current != link {
			name := chatintegrations.LookupRoomName(resultCtx, w.service.deps.Sandboxes, w.owner, created.SessionID)
			w.say(resultCtx, r.id, "Pandbox created "+name+" but could not confirm its link to this channel. Check Pandbox before starting New again.")
			r.clearControls()
			return
		}
		ctx = resultCtx
	}
	w.finishRoomPresentation(ctx, r, created)
}

func (w *worker) showCreateAttachRefusal(ctx context.Context, r *room, sandboxID string) {
	name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, sandboxID)
	w.say(ctx, r.id, "Pandbox kept "+name+" but could not attach it to this channel.")
	r.clearControls()
}

func (w *worker) finishRoomPresentation(ctx context.Context, r *room, created conversation.Conversation) {
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(created.OwnerID, created.SessionID)
	}
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: created.ID}
	r.clearControls()
	w.wakeInput(r, link)
	switch err := w.resumeRoom(ctx, r, link, created.Snapshot()); {
	case err == nil:
		if created.Status == conversation.StatusProvisioning && w.service.deps.Sandboxes != nil {
			sandbox, err := w.service.deps.Sandboxes.Get(ctx, w.owner, created.SessionID)
			if err == nil && sandbox.Provisioning != nil && sandbox.Provisioning.State == "retry_wait" &&
				sandbox.Provisioning.ReasonCode == appRuntime.GitLabRateLimitedReason {
				w.say(ctx, r.id, "Waiting for GitLab rate limit to reset.")
			}
		}
		// An accepted Mattermost create starts delivery at its original
		// sequence, including any Ready event published before attachment.
		if created.MattermostOrigin == nil {
			if notice := creationNotice(created, string(created.Status), created.StatusReason); notice != "" {
				w.say(ctx, r.id, notice)
			}
		}
	case errors.Is(err, errRoomAccessUnconfirmed):
		w.say(w.ctx, r.id, "Pandbox created the room but could not confirm channel access. Check the room in Pandbox before starting New again.")
	case !errors.Is(err, errRoomAccessDenied):
		w.say(w.ctx, r.id, "Pandbox created the room but could not start sending its updates. Check the room in Pandbox.")
	}
}

func buttonLabel(s string) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) > 80 {
		return string(runes[:79]) + "…"
	}
	return string(runes)
}
