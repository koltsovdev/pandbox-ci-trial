package telegram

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
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (draft roomDraft) configuration() conversation.Configuration {
	config := conversation.Configuration{
		ProfileID: draft.profile.ID, ProfileRevision: draft.profile.Revision, RepositoryID: draft.repository,
		AgentFullAccess: true, Messenger: draft.messenger == session.MessengerAll,
		Participants: []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: draft.primary}},
	}
	if draft.messenger == session.MessengerProject {
		config.MessengerScope = string(draft.messenger)
	}
	if draft.pair {
		config.Participants = append(config.Participants, conversation.ConfiguredParticipant{Role: conversation.Peer, Agent: draft.peer})
	}
	return config
}

type wizardCatalog struct {
	profiles []environment.Profile
	status   integrations.Status
	err      error
}

func (w *worker) wizardCatalog(ctx context.Context) wizardCatalog {
	profiles, err := w.service.deps.Profiles.ListEnvironmentProfiles(ctx, w.owner)
	if err != nil {
		return wizardCatalog{err: err}
	}
	status, err := w.service.deps.Integrations(ctx, w.owner)
	return wizardCatalog{profiles, status, err}
}

func (c wizardCatalog) profile(id string) (environment.Profile, bool) {
	index := slices.IndexFunc(c.profiles, func(profile environment.Profile) bool { return profile.ID == id })
	if index < 0 {
		return environment.Profile{}, false
	}
	return c.profiles[index], true
}

type wizardPicker uint8

const (
	wizardChooseProfile wizardPicker = iota
	wizardChooseRepository
	wizardChooseModel
	wizardChooseEffort
)

type wizardRejection struct {
	picker wizardPicker
	role   conversation.Role
	reason string
}

func (c wizardCatalog) prepare(config conversation.Configuration) (conversation.CreateRequest, *wizardRejection) {
	request := conversation.CreateRequest{
		ProfileID: config.ProfileID, ProfileRevision: config.ProfileRevision, ReleaseID: config.ReleaseID, RepositoryID: config.RepositoryID,
		AgentFullAccess: config.AgentFullAccess, Messenger: config.Messenger, MessengerScope: config.MessengerScope,
	}
	if !session.ValidMessengerCreate(config.Messenger, config.MessengerScope, config.RepositoryID) {
		return request, &wizardRejection{picker: wizardChooseRepository, reason: "The saved Messenger choice requires a repository"}
	}
	var participants []conversation.CreateParticipant
	for _, participant := range config.Participants {
		participants = append(participants, conversation.CreateParticipant{Role: participant.Role, Agent: participant.Agent})
	}
	if err := request.SetParticipants(participants); err != nil {
		return request, &wizardRejection{picker: wizardChooseModel, role: conversation.Primary, reason: "Saved participants are unavailable"}
	}
	if c.err != nil {
		return request, &wizardRejection{reason: "Profile or agent availability could not be checked"}
	}
	profile, ok := c.profile(config.ProfileID)
	if !ok {
		return request, &wizardRejection{reason: "Profile unavailable"}
	}
	if profile.Revision != config.ProfileRevision {
		return request, &wizardRejection{reason: fmt.Sprintf("Profile changed (revision %d → %d); choose the profile through Next", config.ProfileRevision, profile.Revision)}
	}
	admission := profile.DecideAdmission(time.Now())
	if reason := chatintegrations.PreparedProfileStatus(profile, time.Now()); reason != "" {
		return request, &wizardRejection{reason: reason}
	}
	if config.ReleaseID != "" && admission.ReleaseID != config.ReleaseID {
		return request, &wizardRejection{reason: "Profile release changed; choose the profile through Next"}
	}
	ready := chatintegrations.ReadyAgents(profile, c.status)
	for _, participant := range participants {
		spec := participant.Agent
		selection := session.AgentSelection{Kind: spec.Kind, Model: spec.Model, Effort: spec.Effort}
		if err := selection.Offered(); err != nil {
			return request, wizardAgentRejection(err, participant.Role)
		}
		if spec.ServiceTier != "" && (spec.Kind != agents.Codex || spec.ServiceTier != conversation.ServiceTierFast) {
			return request, &wizardRejection{picker: wizardChooseModel, role: participant.Role, reason: "The saved service tier is unavailable; choose again"}
		}
		if !slices.ContainsFunc(ready, func(agent agents.Agent) bool { return agent.Kind == spec.Kind }) {
			agent, _ := agents.Lookup(spec.Kind)
			return request, &wizardRejection{reason: agent.Label + " is not ready to launch from this profile"}
		}
	}
	return request, nil
}

func wizardAgentRejection(err error, role conversation.Role) *wizardRejection {
	var selection *session.UnsupportedSelectionError
	if errors.As(err, &selection) && selection.Field == "effort" {
		return &wizardRejection{picker: wizardChooseEffort, role: role, reason: "The selected reasoning effort is unavailable; choose again"}
	}
	return &wizardRejection{picker: wizardChooseModel, role: role, reason: "The selected model is unavailable; choose again"}
}

func (r wizardRejection) text() string {
	return "That configuration is no longer available: " + r.reason + "."
}

type wizardRefused func(context.Context, wizardRejection)

func (w *worker) createWizardRoom(ctx context.Context, r *room, config conversation.Configuration, key string, unavailable wizardRefused) {
	w.createWizardFromStep(ctx, r, config, key, unavailable, r.wizard)
}

func (w *worker) createWizardFromStep(ctx context.Context, r *room, config conversation.Configuration, key string, unavailable wizardRefused, working *wizardView) {
	r.stopWizardObserver()
	defer r.stopWizardObserver()
	catalog := w.wizardCatalog(ctx)
	if catalog.err != nil {
		w.showWizardCreateRetry(ctx, r, config, key, "Pandbox could not check profile or agent availability. Nothing was created.", unavailable, working)
		return
	}
	request, rejection := catalog.prepare(config)
	if rejection != nil {
		unavailable(ctx, *rejection)
		return
	}
	repository, err := w.wizardRepository(ctx, config.RepositoryID)
	if err != nil {
		reason := "Repositories are unavailable: " + chatintegrations.WizardAccessReason(err) + "."
		if wizardRepositoryRefusal(err) {
			unavailable(ctx, wizardRejection{picker: wizardChooseRepository, reason: chatintegrations.WizardAccessReason(err) + "; choose a repository again"})
		} else {
			w.showWizardCreateRetry(ctx, r, config, key, reason+" Nothing was created.", unavailable, working)
		}
		return
	}
	if err := w.guard(ctx, r, Link{}, ""); err != nil {
		return
	}
	request.OwnerID, request.IdempotencyKey = w.owner, w.actionKey(r, "create", key)
	kind := "conversation"
	if len(config.Participants) == 2 {
		kind = "pair"
	}
	w.presentWizard(ctx, r, wizardView{text: "Creating the " + kind + ": " + wizardSummary(config, catalog, repository)})
	created, err := w.service.deps.Conversations.Create(ctx, request)
	if err != nil {
		w.wizardCreateFailedFromStep(r, config, key, created, err, unavailable, working)
		return
	}
	w.linkCreatedRoom(ctx, r, created)
}

func (w *worker) wizardCreateFailedFromStep(r *room, config conversation.Configuration, key string, created conversation.Conversation, err error, unavailable wizardRefused, working *wizardView) {
	ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
	defer cancel()
	if created.ID == "" {
		if refusal := wizardCreateRefusal(err, config); refusal != nil {
			unavailable(ctx, *refusal)
			return
		}
		var notStarted *session.CreateNotStartedError
		if errors.As(err, &notStarted) {
			notice := "Pandbox could not start room creation (" + chatintegrations.WizardAccessReason(err) + "). Nothing was created."
			w.showWizardCreateRetry(ctx, r, config, key, notice, unavailable, working)
			return
		}
	}
	name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, created.SessionID)
	notice := "Pandbox could not confirm creation of " + name + "."
	w.blockWizard(ctx, r, created.ID, notice+" "+wizardWebCheck(name))
}

func (w *worker) showWizardCreateRetry(ctx context.Context, r *room, config conversation.Configuration, key, notice string, unavailable wizardRefused, working *wizardView) {
	retry := choice{"Retry", func(ctx context.Context, _ string) {
		w.createWizardFromStep(ctx, r, config, key, unavailable, working)
	}}
	view := wizardView{text: notice, rows: [][]choice{{retry, w.wizardStartOver(r)}}}
	if working != nil {
		view.text = working.text + "\n\n" + notice
		view.rows = append(slices.Clone(working.rows), []choice{retry})
	}
	w.presentWizard(ctx, r, view)
}

func wizardWebCheck(name string) string {
	where := "a recent sandbox matching your choices"
	if name != chatintegrations.UnnamedRoom {
		where = name + " or " + where
	}
	return "Open Pandbox in your browser and check the workspace’s Sessions list for " + where +
		". New stays blocked in this chat until Pandbox can confirm the result."
}

func (w *worker) blockWizard(ctx context.Context, r *room, conversationID, notice string) {
	r.wizardBlocked, r.wizardBlockedID = notice, conversationID
	w.presentWizard(ctx, r, wizardView{text: notice})
}

func wizardRepositoryRefusal(err error) bool {
	return errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrNotConnected) || errors.Is(err, repositories.ErrRejected)
}

func wizardCreateRefusal(err error, config conversation.Configuration) *wizardRejection {
	var preparation *session.EnvironmentPreparationError
	var selection *session.UnsupportedSelectionError
	var launch *appRuntime.AgentLaunchError
	switch {
	case wizardRepositoryRefusal(err):
		return &wizardRejection{picker: wizardChooseRepository, reason: chatintegrations.WizardAccessReason(err) + "; choose a repository again"}
	case errors.As(err, &selection):
		for _, p := range config.Participants {
			if p.Agent.Kind == selection.Kind && (p.Agent.Model == selection.Value || p.Agent.Effort == selection.Value) {
				return wizardAgentRejection(err, p.Role)
			}
		}
		return wizardAgentRejection(err, conversation.Primary)
	case errors.As(err, &preparation):
		reason := chatintegrations.StateLabel(preparation.Profile.DecideAdmission(time.Now()).ReasonCode)
		return &wizardRejection{reason: "Profile is not ready: " + reason}
	case errors.Is(err, environment.ErrProfileNotFound), errors.Is(err, environment.ErrProfileConflict), errors.Is(err, environment.ErrReleaseConflict):
		return &wizardRejection{reason: "The selected profile changed; choose the profile again"}
	case errors.As(err, &launch) && !launch.Temporary():
		return &wizardRejection{reason: launch.Message()}
	case errors.Is(err, session.ErrToolUnavailable):
		return &wizardRejection{reason: "An agent is no longer available from this profile"}
	default:
		return nil
	}
}

func (w *worker) linkCreatedRoom(ctx context.Context, r *room, created conversation.Conversation) {
	link := Link{OwnerID: w.owner, BotID: w.config.BotID, ChatID: r.id, ConversationID: created.ID}
	var generation string
	insert := func(ctx context.Context, _ conversation.Conversation) error {
		var err error
		generation, err = w.service.deps.Links.InsertTelegramConnectedLink(ctx, link, created.EventSeq)
		return err
	}
	var err error
	if connections := w.service.deps.Connections; connections != nil {
		err = connections.UnderUnlinkedSandbox(ctx, w.owner, created, insert)
	} else {
		err = insert(ctx, created)
	}
	if err != nil {
		resultCtx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
		defer cancel()
		current, lookupErr := w.link(resultCtx, r)
		if lookupErr != nil || current != link {
			name := chatintegrations.LookupRoomName(resultCtx, w.service.deps.Sandboxes, w.owner, created.SessionID)
			if lookupErr == nil && errors.Is(err, chatintegrations.ErrConversationLinked) {
				w.presentWizard(resultCtx, r, wizardView{text: name + " was connected in another chat. Send /new to create another room."})
				r.stopWizardObserver()
				r.wizard, r.wizardCard, r.menu = nil, nil, nil
				return
			}
			w.blockWizard(resultCtx, r, created.ID, "Pandbox created "+name+" but could not confirm the chat link. "+wizardWebCheck(name))
			return
		}
		ctx = resultCtx
	}
	r.stopWizardObserver()
	r.wizard, r.menu = nil, nil
	r.wizardBlocked, r.wizardBlockedID = "", ""
	// The card is only needed for the ready edit. A failed edit must not
	// retain a completed wizard after this link closes.
	defer func() { r.wizardCard = nil }()
	if w.startLinkedRoom(ctx, r, link, generation, created) {
		w.readyRoom(ctx, r, link, created)
		w.installLinkCommands(ctx, link, created.Paired())
	}
}

func (w *worker) startLinkedRoom(ctx context.Context, r *room, link Link, generation string, created conversation.Conversation) bool {
	if changed := w.service.deps.ConversationChanged; changed != nil {
		changed(created.OwnerID, created.SessionID)
	}
	w.workspaceChanged()
	r.freshGeneration = generation
	w.startPresence(ctx, r, link)
	if err := w.followOutput(ctx, r, link); err != nil {
		if errors.Is(err, errAccessDenied) || errors.Is(err, errAccessUnknown) {
			return false
		}
	}
	return true
}
