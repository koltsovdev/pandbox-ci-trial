package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (w *worker) chooseProfile(ctx context.Context, r *room, draft roomDraft, page int, notice string) {
	w.presentWizard(ctx, r, w.readWizardProfiles(ctx, r, draft, page, nil, notice))
}

func (w *worker) readWizardProfiles(ctx context.Context, r *room, draft roomDraft, page int, previous []environment.Profile, notice string) wizardView {
	profiles, readErr := w.service.deps.Profiles.ListEnvironmentProfiles(ctx, w.owner)
	if readErr != nil {
		profiles = previous
	}
	lines := []string{"Choose a ready profile:"}
	var ready []environment.Profile
	now := time.Now()
	for _, profile := range profiles {
		if reason := chatintegrations.PreparedProfileStatus(profile, now); reason != "" {
			lines = append(lines, profile.Name+": "+reason)
		} else {
			ready = append(ready, profile)
		}
	}
	refresh := "Refresh"
	if readErr != nil {
		refresh = "Retry"
		lines = append(lines, "Profiles are unavailable: "+chatintegrations.WizardAccessReason(readErr)+".")
	}
	if notice != "" {
		lines = append(lines, notice)
	}

	const pageSize = 8
	page = min(page, max(0, (len(ready)-1)/pageSize))
	var options []choice
	var keys strings.Builder
	for _, profile := range ready[page*pageSize : min(len(ready), (page+1)*pageSize)] {
		fmt.Fprintf(&keys, "%q:%d;", profile.ID, profile.Revision)
		options = append(options, choice{profile.Name, func(ctx context.Context, _ string) {
			next := draft
			next.profile = profile
			next.repository = ""
			next.repoPage = wizardRepositoryPage{}
			w.chooseRepository(ctx, r, next, 0)
		}})
	}
	move := func(label string, nextPage int) {
		options = append(options, choice{label, func(ctx context.Context, _ string) {
			w.presentWizard(ctx, r, w.readWizardProfiles(ctx, r, draft, nextPage, profiles, ""))
		}})
	}
	if page > 0 {
		move("Previous page", page-1)
	}
	if (page+1)*pageSize < len(ready) {
		move("Next page", page+1)
	}
	move(refresh, page)
	view := w.wizardStep(r, draft, strings.Join(lines, "\n"), options)
	view.key = keys.String()
	view.refresh = func(ctx context.Context) wizardView {
		return w.readWizardProfiles(ctx, r, draft, page, profiles, notice)
	}
	return view
}

type wizardRepositoryPage struct {
	page   int
	result repositories.Page
	loaded bool
}

func (w *worker) chooseRepository(ctx context.Context, r *room, draft roomDraft, page int) {
	deps := w.service.deps
	var result repositories.Page
	var err error
	if page == 0 {
		result, err = session.AuthorizedRecentRepositories(ctx, deps.RepositoryHistory, deps.Repositories, w.owner, 5)
	} else if deps.Repositories == nil {
		err = repositories.ErrUnavailable
	} else {
		result, err = deps.Repositories.List(ctx, w.owner, "", page, 10)
	}
	notice := ""
	if err == nil {
		draft.repoPage = wizardRepositoryPage{page: page, result: result, loaded: true}
	} else {
		notice = "Repositories are unavailable: " + chatintegrations.WizardAccessReason(err) + "."
		if draft.repoPage.loaded {
			notice += " Showing the last available page."
		}
	}
	w.showWizardRepository(ctx, r, draft, page, notice)
}

func (w *worker) showWizardRepository(ctx context.Context, r *room, draft roomDraft, retryPage int, notice string) {
	shown := draft.repoPage
	lines := []string{"Profile: " + draft.profile.Name, "Choose a repository:"}
	if notice != "" {
		lines = append(lines, notice)
	}
	for _, source := range shown.result.IncompleteSources {
		lines = append(lines, chatintegrations.RepositorySourceLabel(source)+" repository results may be incomplete.")
	}
	var options []choice
	for _, repo := range shown.result.Repositories {
		options = append(options, choice{chatintegrations.RepositoryLabel(repo), func(ctx context.Context, _ string) {
			next := draft
			next.repository = repo.ID
			w.chooseModel(ctx, r, next, conversation.Primary)
		}})
	}
	move := func(label string, page int) {
		options = append(options, choice{label, func(ctx context.Context, _ string) { w.chooseRepository(ctx, r, draft, page) }})
	}
	if shown.loaded {
		if shown.page == 0 && w.service.deps.Repositories != nil {
			if notice == "" || retryPage != 1 {
				move("More repositories", 1)
			}
		} else if shown.page > 0 {
			move("Previous", shown.page-1)
		}
		if shown.result.NextPage != nil && (notice == "" || retryPage != *shown.result.NextPage) {
			move("Next", *shown.result.NextPage)
		}
	}
	if notice != "" {
		move("Retry", retryPage)
	}
	if draft.messenger == session.MessengerProject {
		lines = append(lines, "Messenger for this project requires a repository. No repository creates the room with Messenger off.")
	}
	options = append(options, choice{"No repository", func(ctx context.Context, _ string) {
		next := draft
		next.repository = ""
		if next.messenger == session.MessengerProject {
			next.messenger = session.MessengerOff
		}
		w.chooseModel(ctx, r, next, conversation.Primary)
	}})
	w.showWizardStep(ctx, r, draft, strings.Join(lines, "\n"), options...)
}

func wizardModelPrompt(draft roomDraft, role conversation.Role) string {
	roleLabel := "agent"
	if role == conversation.Peer {
		roleLabel = "peer (read-only)"
	} else if draft.pair {
		roleLabel = "primary agent (changes files)"
	}
	text := "Choose the model of the " + roleLabel + ":"
	if role == conversation.Peer {
		text = "Primary: " + wizardAgentLabel(draft.primary) + "\n" + text
	}
	return text
}

func (w *worker) chooseModel(ctx context.Context, r *room, draft roomDraft, role conversation.Role) {
	w.showWizardModels(ctx, r, draft, role, "")
}

func (w *worker) showWizardModels(ctx context.Context, r *room, draft roomDraft, role conversation.Role, notice string) {
	status, err := w.service.deps.Integrations(ctx, w.owner)
	text := wizardModelPrompt(draft, role)
	if notice != "" {
		text += "\n" + notice
	}
	var options []choice
	if err == nil {
		for _, agent := range chatintegrations.ReadyAgents(draft.profile, status) {
			for _, model := range agent.Models {
				label := agent.Label + " · " + model.Label
				options = append(options, choice{label, func(ctx context.Context, key string) {
					spec := conversation.AgentSpec{Kind: agent.Kind, Model: model.ID}
					if !model.SupportsEffort {
						w.selectWizardAgent(ctx, r, draft, role, spec, key)
						return
					}
					w.chooseEffort(ctx, r, draft, role, agent, model, spec)
				}})
			}
		}
	}
	if len(options) == 0 {
		if err != nil {
			text += "\nPandbox could not check agent availability."
		} else {
			text += "\nNo agent in this profile is connected and ready to launch. Check Integrations in Pandbox."
		}
		options = append(options, choice{"Retry", func(ctx context.Context, _ string) { w.chooseModel(ctx, r, draft, role) }})
	}
	w.showWizardStep(ctx, r, draft, text, options...)
}

func (w *worker) chooseEffort(ctx context.Context, r *room, draft roomDraft, role conversation.Role, agent agents.Agent, model agents.Model, spec conversation.AgentSpec) {
	w.showWizardEfforts(ctx, r, draft, role, agent, model, spec, "")
}

func (w *worker) showWizardEfforts(ctx context.Context, r *room, draft roomDraft, role conversation.Role, agent agents.Agent, model agents.Model, spec conversation.AgentSpec, notice string) {
	options := make([]choice, 0, len(agent.Efforts))
	for _, effort := range agent.Efforts {
		selected := spec
		selected.Effort = effort.ID
		options = append(options, choice{effort.Label, func(ctx context.Context, key string) {
			w.selectWizardAgent(ctx, r, draft, role, selected, key)
		}})
	}
	text := fmt.Sprintf("Model: %s · %s\nChoose reasoning effort:", agent.Label, model.Label)
	if role == conversation.Peer {
		text = "Primary: " + wizardAgentLabel(draft.primary) + "\nPeer (read-only)\n" + text
	} else if draft.pair {
		text = "Primary agent (changes files)\n" + text
	}
	if notice != "" {
		text += "\n" + notice
	}
	w.showWizardStep(ctx, r, draft, text, options...)
}

func (w *worker) selectWizardAgent(ctx context.Context, r *room, draft roomDraft, role conversation.Role, spec conversation.AgentSpec, key string) {
	if role == conversation.Peer {
		draft.peer = spec
	} else {
		draft.primary = spec
		if draft.pair {
			w.chooseModel(ctx, r, draft, conversation.Peer)
			return
		}
	}
	w.createWizardRoom(ctx, r, draft.configuration(), key, func(ctx context.Context, rejection wizardRejection) {
		w.reopenWizardPicker(ctx, r, draft, rejection)
	})
}

func (w *worker) reopenWizardPicker(ctx context.Context, r *room, draft roomDraft, rejection wizardRejection) {
	notice := rejection.text()
	switch rejection.picker {
	case wizardChooseRepository:
		w.showWizardRepository(ctx, r, draft, draft.repoPage.page, notice)
	case wizardChooseEffort:
		spec := draft.primary
		if rejection.role == conversation.Peer {
			spec = draft.peer
		}
		agent, ok := agents.Lookup(spec.Kind)
		if model, found := agent.Model(spec.Model); ok && found && model.SupportsEffort {
			w.showWizardEfforts(ctx, r, draft, rejection.role, agent, model, spec, notice)
		} else {
			w.showWizardModels(ctx, r, draft, rejection.role, notice)
		}
	case wizardChooseModel:
		w.showWizardModels(ctx, r, draft, rejection.role, notice)
	default:
		w.chooseProfile(ctx, r, draft, 0, notice)
	}
}
