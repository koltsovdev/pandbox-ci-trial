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
	"github.com/koltsovdev/pandbox/internal/repositories"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (w *worker) recheckWizardSelection(ctx context.Context, r *room, draft wizard) (wizard, bool) {
	catalog := w.wizardCatalog(ctx)
	if catalog.profilesErr != nil {
		w.wizardStepFailure(ctx, r, "Profiles are unavailable: "+chatintegrations.WizardAccessReason(catalog.profilesErr)+".")
		return draft, false
	}
	profile, reason := resolveWizardProfile(catalog.profiles, draft.profile)
	if reason != "" {
		w.setWizardView(ctx, r, w.profileWizardView(r, draft, catalog.profiles, nil, "That configuration is no longer available: "+reason+"."), false)
		return draft, false
	}
	draft.profile = profile
	if catalog.statusErr != nil {
		w.wizardStepFailure(ctx, r, "Pandbox could not check agent availability. Try again.")
		return draft, false
	}
	selections := []conversation.CreateParticipant{{Role: conversation.Primary, Agent: draft.primary}}
	if draft.pair {
		selections = append(selections, conversation.CreateParticipant{Role: conversation.Peer, Agent: draft.peer})
	}
	for _, p := range selections {
		if reason := wizardSelectionStatus(draft.profile, catalog, p.Agent); reason != "" {
			w.setWizardView(ctx, r, w.profileWizardView(r, draft, catalog.profiles, nil, "That configuration is no longer available: "+reason+"."), false)
			return draft, false
		}
	}
	return draft, true
}

func resolveWizardProfile(profiles []environment.Profile, selected environment.Profile) (environment.Profile, string) {
	i := slices.IndexFunc(profiles, func(p environment.Profile) bool { return p.ID == selected.ID })
	if i < 0 {
		return environment.Profile{}, "Profile unavailable"
	}
	current := profiles[i]
	if current.Revision != selected.Revision {
		return current, fmt.Sprintf("Profile changed (revision %d → %d); choose the profile again", selected.Revision, current.Revision)
	}
	return current, chatintegrations.PreparedProfileStatus(current, time.Now())
}

func wizardSelectionStatus(profile environment.Profile, catalog wizardCatalog, spec conversation.AgentSpec) string {
	selection := session.AgentSelection{Kind: spec.Kind, Model: spec.Model, Effort: spec.Effort}
	if selection.Offered() != nil {
		return "Model or effort is no longer offered by Pandbox; choose again"
	}
	agent, _ := agents.Lookup(spec.Kind)
	if !wizardAgentAvailable(profile, catalog.status, agent) {
		return agent.Label + " is not ready to launch from this profile"
	}
	return ""
}

func (w *worker) wizardStepFailure(ctx context.Context, r *room, notice string) {
	if r.wizard == nil {
		return
	}
	view := r.wizard.view
	groups := slices.Clone(view.groups)
	if len(groups) > 1 && len(groups[len(groups)-1].choices) == 0 {
		groups[len(groups)-1].text = notice
	} else {
		groups = append(groups, controlGroup{text: notice})
	}
	w.setWizardView(ctx, r, makeWizardView(view.values, groups...), false)
}

func (w *worker) recoverWizardCreate(ctx context.Context, r *room, draft wizard, workingView *wizardView, actionID string, err error) bool {
	var launch *appRuntime.AgentLaunchError
	agentUnavailable := errors.Is(err, session.ErrToolUnavailable) || (errors.As(err, &launch) && !launch.Temporary())
	if !recentCreateUnavailable(err) && !agentUnavailable {
		var beforeWrite *session.CreateNotStartedError
		if !errors.As(err, &beforeWrite) {
			return false
		}
		w.retryWizardCreate(ctx, r, draft, workingView, actionID, err)
		return true
	}
	notice := "That configuration is no longer available: "
	if draft.recent != nil {
		shown, _ := w.savedWizardMessenger(ctx)
		manual := wizard{messenger: shown.Mode, shownMessenger: shown, fullAccess: wizardFullAccess}
		w.showWizardStart(ctx, r, manual, w.readWizardRecents(ctx), notice+"choose another configuration.")
		return true
	}
	var selection *session.UnsupportedSelectionError
	switch {
	case agentUnavailable:
		reason := "an agent is no longer available from this profile"
		if launch != nil {
			reason = launch.Message()
		}
		w.chooseProfile(ctx, r, draft, notice+reason+".")
	case errors.As(err, &selection):
		w.chooseProfile(ctx, r, draft, notice+"the selected model or reasoning effort is unavailable.")
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrNotConnected), errors.Is(err, repositories.ErrRejected):
		if draft.repoPage.shown {
			w.showRepositoryPage(ctx, r, draft, wizardRepositoryError(err))
		} else {
			w.chooseProfile(ctx, r, draft, wizardRepositoryError(err))
		}
	default:
		var preparation *session.EnvironmentPreparationError
		reason := "the selected profile changed"
		if errors.As(err, &preparation) {
			reason = chatintegrations.PreparedProfileStatus(preparation.Profile, time.Now())
		}
		w.chooseProfile(ctx, r, draft, notice+reason+".")
	}
	return true
}

func (w *worker) retryWizardCreate(ctx context.Context, r *room, draft wizard, workingView *wizardView, actionID string, err error) {
	notice := "Pandbox could not start room creation (" + chatintegrations.WizardAccessReason(err) + "). Nothing was created."
	retry := choice{"Retry", func(ctx context.Context, _ string) {
		w.createRoomFromView(ctx, r, draft, actionID, workingView)
	}}
	if workingView == nil {
		w.showWizardStep(ctx, r, draft, notice, retry)
		return
	}
	groups := slices.Clone(workingView.groups)
	groups = append(groups, controlGroup{text: notice, choices: []choice{retry}})
	w.setWizardView(ctx, r, makeWizardView(workingView.values, groups...), false)
}

const readyCommands = "\n\n" +
	"- `status` Show the room and agent status.\n" +
	"- `cancel` Cancel the current turn. In the peer’s thread, cancel the peer’s turn.\n" +
	"- `close` Close the room and apply the sandbox close policy.\n" +
	"- `model` Choose a Codex agent's model and reasoning effort. In the peer's thread, choose the peer's.\n" +
	"- `messenger` Show or switch the Messenger scope.\n" +
	"- `recap` Turn the session recap on or off.\n\n" +
	"Send `close` as a new top-level message in the channel to apply the Sandbox close policy."

func creationNotice(current conversation.Conversation, status, reason string) string {
	primary := agentDisplayName(current.View(conversation.Primary).Spec)
	switch conversation.Status(status) {
	case conversation.StatusActive:
		if current.Paired() {
			peer := agentDisplayName(current.View(conversation.Peer).Spec)
			return fmt.Sprintf("Pair is ready: %s and %s.\nWrite a message to give the primary agent a task. Reply in a thread of %s to talk to the peer directly.", primary, peer, peer) + readyCommands
		}
		return "Ready: " + primary + ".\nWrite a message to give it a task." + readyCommands
	case conversation.StatusFailed:
		if reason == appRuntime.GitLabRateLimitExhaustedReason {
			return session.GitLabRateLimitFailureMessage
		}
		prefix := "The conversation failed: "
		if current.Paired() {
			prefix = "Pair failed: "
		}
		if reason == "" {
			reason = status
		}
		return prefix + strings.ReplaceAll(reason, "_", " ") + "."
	default:
		return ""
	}
}
