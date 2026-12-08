package mattermost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

type wizardCatalog struct {
	profiles    []environment.Profile
	status      integrations.Status
	profilesErr error
	statusErr   error
}

func (w *worker) wizardCatalog(ctx context.Context) wizardCatalog {
	profiles, profilesErr := w.service.deps.Profiles.ListEnvironmentProfiles(ctx, w.owner)
	if profilesErr != nil {
		return wizardCatalog{profilesErr: profilesErr}
	}
	status, statusErr := w.service.deps.Integrations(ctx, w.owner)
	return wizardCatalog{profiles, status, profilesErr, statusErr}
}

type wizardRecentRow struct {
	Entry                conversation.Configuration
	Summary, Unavailable string
}

type wizardRecentChoice struct {
	entry  conversation.Configuration
	manual wizard
}

func (w *worker) recheckWizardRecent(ctx context.Context, r *room, recent *wizardRecentChoice) (wizard, bool) {
	draft, unavailable := wizardRecent(recent.entry, w.wizardCatalog(ctx), w.readRecentRepository(ctx, recent.entry.RepositoryID))
	if unavailable != "" {
		w.showWizardStart(ctx, r, recent.manual, w.readWizardRecents(ctx), "That configuration is no longer available: "+unavailable+".")
		return wizard{}, false
	}
	draft.recent = recent
	return draft, true
}

type wizardRecentList struct {
	Rows    []wizardRecentRow
	Warning string
}

func (w *worker) readWizardRecents(ctx context.Context) wizardRecentList {
	ctx, cancel := context.WithTimeout(ctx, wizardReadTimeout)
	defer cancel()
	var list wizardRecentList
	entries, err := w.service.deps.Conversations.RecentConfigurations(ctx, w.owner)
	if err != nil {
		list.Warning = "Recent configurations are unavailable."
		return list
	}
	if len(entries) == 0 {
		return list
	}
	catalog := w.wizardCatalog(ctx)
	// Several configurations can share a repository. Check once when opening
	// or refreshing the card, and check the selected repository again at Create.
	repositoryChecks := make(map[string]wizardRecentRepository)
	for _, entry := range entries[:min(len(entries), conversation.RecentConfigurationLimit)] {
		repo, found := repositoryChecks[entry.RepositoryID]
		if !found && entry.RepositoryID != "" {
			repo = w.readRecentRepository(ctx, entry.RepositoryID)
			repositoryChecks[entry.RepositoryID] = repo
		}
		draft, unavailable := wizardRecent(entry.Configuration, catalog, repo)
		list.Rows = append(list.Rows, wizardRecentRow{Entry: entry.Configuration, Summary: wizardSummary(draft), Unavailable: unavailable})
	}
	return list
}

type wizardRecentRepository struct{ label, status string }

func (w *worker) readRecentRepository(ctx context.Context, id string) wizardRecentRepository {
	if id == "" {
		return wizardRecentRepository{}
	}
	repo, err := w.service.deps.Repositories.Get(ctx, w.owner, id)
	switch {
	case err == nil:
		return wizardRecentRepository{label: chatintegrations.RepositoryLabel(repo)}
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrNotConnected):
		return wizardRecentRepository{label: "repository " + id, status: "Repository unavailable"}
	default:
		return wizardRecentRepository{label: "repository " + id, status: "Repository availability unknown"}
	}
}

func wizardRecent(entry conversation.Configuration, catalog wizardCatalog, repo wizardRecentRepository) (wizard, string) {
	draft := wizard{
		profile:   environment.Profile{ID: entry.ProfileID, Name: entry.ProfileID},
		releaseID: entry.ReleaseID, repository: entry.RepositoryID,
		repoLabel:  repo.label,
		messenger:  session.MessengerPosition(entry.Messenger, entry.MessengerScope),
		fullAccess: entry.AgentFullAccess,
	}
	if i := slices.IndexFunc(catalog.profiles, func(p environment.Profile) bool { return p.ID == entry.ProfileID }); i >= 0 {
		draft.profile = catalog.profiles[i]
	}
	participants := make([]conversation.CreateParticipant, 0, len(entry.Participants))
	for _, participant := range entry.Participants {
		participants = append(participants, conversation.CreateParticipant{Role: participant.Role, Agent: participant.Agent})
		if participant.Role == conversation.Peer {
			draft.peer, draft.pair = participant.Agent, true
		} else if participant.Role == conversation.Primary {
			draft.primary = participant.Agent
		}
	}
	var request conversation.CreateRequest
	if request.SetParticipants(participants) != nil {
		return draft, "Saved participants are unavailable"
	}
	switch {
	case !session.ValidMessengerCreate(entry.Messenger, entry.MessengerScope, entry.RepositoryID):
		return draft, "The saved Messenger choice requires a repository"
	case catalog.profilesErr != nil:
		return draft, "Profiles are unavailable: " + chatintegrations.WizardAccessReason(catalog.profilesErr)
	case draft.profile.Revision == 0:
		return draft, "Profile unavailable"
	case draft.profile.Revision != entry.ProfileRevision:
		return draft, fmt.Sprintf("Profile changed (revision %d → %d); choose the profile through Next", entry.ProfileRevision, draft.profile.Revision)
	}
	admission := draft.profile.DecideAdmission(time.Now())
	if status := chatintegrations.PreparedProfileStatus(draft.profile, time.Now()); status != "" {
		return draft, status
	}
	if entry.ReleaseID != "" && admission.ReleaseID != entry.ReleaseID {
		return draft, "Profile release changed; choose the profile through Next"
	}
	switch {
	case repo.status != "":
		return draft, repo.status
	case catalog.statusErr != nil:
		return draft, "Agent availability could not be checked"
	}
	for _, participant := range participants {
		spec := participant.Agent
		selection := session.AgentSelection{Kind: spec.Kind, Model: spec.Model, Effort: spec.Effort}
		if selection.Offered() != nil || spec.ServiceTier != "" && (spec.Kind != agents.Codex || spec.ServiceTier != conversation.ServiceTierFast) {
			return draft, "Model or effort is no longer offered by Pandbox; choose again"
		}
		agent, _ := agents.Lookup(spec.Kind)
		if !wizardHasAgent(draft.profile, agent) {
			return draft, "Selected agent is missing from profile"
		}
		if !wizardAgentAvailable(draft.profile, catalog.status, agent) {
			return draft, agent.Label + " is not ready to launch from this profile"
		}
	}
	draft.primary = request.Primary
	if request.Peer != nil {
		draft.peer = *request.Peer
	}
	return draft, ""
}

func wizardSummary(draft wizard) string {
	displayAgent := func(spec conversation.AgentSpec) string {
		name := agentDisplayName(spec)
		if spec.ServiceTier != "" {
			name += " · " + spec.ServiceTier
		}
		return name
	}
	mode, participants := "Solo", displayAgent(draft.primary)
	if draft.pair {
		mode, participants = "Pair", participants+" → "+displayAgent(draft.peer)
	}
	repository := draft.repoLabel
	if repository == "" {
		repository = "no repository"
	}
	label := fmt.Sprintf("%s · %s · %s · %s", mode, draft.profile.Name, repository, participants)
	if !draft.fullAccess {
		label += " · restricted access"
	}
	if draft.messenger.Enabled() {
		label += " · messenger: " + wizardMessengerLabel(draft.messenger)
	}
	return label
}

func recentCreateUnavailable(err error) bool {
	var preparation *session.EnvironmentPreparationError
	var selection *session.UnsupportedSelectionError
	return errors.Is(err, environment.ErrProfileNotFound) || errors.Is(err, environment.ErrProfileConflict) ||
		errors.Is(err, environment.ErrReleaseConflict) || errors.Is(err, repositories.ErrNotFound) ||
		errors.Is(err, repositories.ErrNotConnected) || errors.Is(err, repositories.ErrRejected) ||
		errors.As(err, &preparation) || errors.As(err, &selection)
}
