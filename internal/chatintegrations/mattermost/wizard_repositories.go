package mattermost

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

const wizardRecentRepositoryLimit = 5

func (w *worker) chooseProfile(ctx context.Context, r *room, draft wizard, notice string) {
	w.setWizardView(ctx, r, w.readWizardProfiles(ctx, r, draft, nil, notice), false)
}

func (w *worker) readWizardProfiles(ctx context.Context, r *room, draft wizard, previous []environment.Profile, notice string) wizardView {
	profiles, err := w.service.deps.Profiles.ListEnvironmentProfiles(ctx, w.owner)
	if err != nil {
		profiles = previous
	}
	return w.profileWizardView(r, draft, profiles, err, notice)
}

func (w *worker) profileWizardView(r *room, draft wizard, profiles []environment.Profile, readErr error, notice string) wizardView {
	lines := []string{"Choose a ready profile:"}
	var options []choice
	type profileChoice struct {
		ID       string
		Revision int64
	}
	var keys []profileChoice
	now := time.Now()
	for _, profile := range profiles {
		if status := chatintegrations.PreparedProfileStatus(profile, now); status != "" {
			lines = append(lines, profile.Name+": "+status)
			continue
		}
		keys = append(keys, profileChoice{profile.ID, profile.Revision})
		options = append(options, choice{profile.Name, func(ctx context.Context, _ string) {
			w.selectWizardProfile(ctx, r, draft, profiles, profile)
		}})
	}
	refresh := "Refresh"
	if readErr != nil {
		lines = append(lines, "Profiles are unavailable: "+chatintegrations.WizardAccessReason(readErr)+".")
		refresh = "Retry"
	}
	if notice != "" {
		lines = append(lines, notice)
	}
	reload := func(ctx context.Context) wizardView { return w.readWizardProfiles(ctx, r, draft, profiles, "") }
	options = append(options, choice{refresh, func(ctx context.Context, _ string) {
		w.setWizardView(ctx, r, reload(ctx), false)
	}})
	view := makeWizardView(struct {
		Selection any
		Profiles  []profileChoice
	}{wizardSelection(draft), keys},
		wizardStep(draft, strings.Join(lines, "\n"), options))
	view.refresh = func(ctx context.Context) wizardView { return w.readWizardProfiles(ctx, r, draft, profiles, notice) }
	view.reloadProfiles = reload
	return view
}

func (w *worker) selectWizardProfile(ctx context.Context, r *room, draft wizard, previous []environment.Profile, selected environment.Profile) {
	profiles, err := w.service.deps.Profiles.ListEnvironmentProfiles(ctx, w.owner)
	if err != nil {
		w.setWizardView(ctx, r, w.profileWizardView(r, draft, previous, err, ""), false)
		return
	}
	current, reason := resolveWizardProfile(profiles, selected)
	if reason != "" {
		w.setWizardView(ctx, r, w.profileWizardView(r, draft, profiles, nil, reason+"."), false)
		return
	}
	next := draft
	next.profile, next.releaseID = current, ""
	next.repoPage = wizardRepositoryPage{}
	w.chooseRepository(ctx, r, next, 0, func(err error) {
		view := w.profileWizardView(r, draft, profiles, nil, wizardRepositoryError(err))
		w.setWizardView(ctx, r, view, false)
	})
}

type wizardRepositoryPage struct {
	page        int
	view        repositories.Page
	shown       bool
	unavailable bool
}

func (w *worker) chooseRepository(ctx context.Context, r *room, draft wizard, page int, onError func(error)) {
	var repos repositories.Page
	var err error
	if page == 0 {
		repos, err = session.AuthorizedRecentRepositories(ctx, w.service.deps.RepositoryHistory, w.service.deps.Repositories, w.owner, wizardRecentRepositoryLimit)
	} else {
		repos, err = w.service.deps.Repositories.List(ctx, w.owner, "", page, wizardRepositoryPageSize)
	}
	if err != nil {
		switch {
		case draft.repoPage.shown:
			w.showRepositoryPage(ctx, r, draft, wizardRepositoryError(err))
		case errors.Is(err, repositories.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
			draft.repoPage = wizardRepositoryPage{page: page, shown: true, unavailable: true}
			w.showRepositoryPage(ctx, r, draft, wizardRepositoryError(err))
		default:
			onError(err)
		}
		return
	}
	draft.repoPage = wizardRepositoryPage{page: page, view: repos, shown: true}
	w.showRepositoryPage(ctx, r, draft, "")
}

func (w *worker) showRepositoryPage(ctx context.Context, r *room, draft wizard, notice string) {
	page, repos := draft.repoPage.page, draft.repoPage.view
	lines := []string{"Profile: **" + draft.profile.Name + "**", "Choose a repository:"}
	var options []choice
	for _, repo := range repos.Repositories {
		next := draft
		next.repository, next.repoLabel = repo.ID, chatintegrations.RepositoryLabel(repo)
		options = append(options, choice{next.repoLabel, func(ctx context.Context, _ string) {
			w.chooseWizardModel(ctx, r, next, conversation.Primary)
		}})
	}
	for _, source := range repos.IncompleteSources {
		lines = append(lines, chatintegrations.RepositorySourceLabel(source)+" repository results may be incomplete.")
	}
	if draft.messenger == session.MessengerProject {
		lines = append(lines, "Messenger for this project requires a repository. No repository creates the room with Messenger off.")
	}
	if notice != "" {
		lines = append(lines, notice)
	}
	move := func(label string, target int) {
		options = append(options, choice{label, func(ctx context.Context, _ string) {
			w.chooseRepository(ctx, r, draft, target, nil)
		}})
	}
	switch {
	case draft.repoPage.unavailable:
		move("Retry", page)
	case page == 0:
		move("More repositories", 1)
	case page > 1:
		move("Previous", page-1)
	}
	if repos.NextPage != nil && page > 0 {
		move("Next", *repos.NextPage)
	}
	options = append(options, choice{"No repository", func(ctx context.Context, _ string) {
		next := draft
		next.repository, next.repoLabel = "", ""
		if next.messenger == session.MessengerProject {
			next.messenger = session.MessengerOff
		}
		w.chooseWizardModel(ctx, r, next, conversation.Primary)
	}})
	w.setWizardView(ctx, r, makeWizardView(struct {
		Selection    any
		Page         int
		Repositories []repositories.Repository
	}{
		wizardSelection(draft), page, repos.Repositories}, wizardStep(draft, strings.Join(lines, "\n"), options)), false)
}

func wizardRepositoryError(err error) string {
	return "Repositories are unavailable: " + chatintegrations.WizardAccessReason(err) + "."
}
