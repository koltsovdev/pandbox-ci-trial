package mattermost

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/koltsovdev/pandbox/internal/session"
)

const wizardMessengerReadWarning = "Pandbox could not read the saved Messenger setting. Use Retry to check it again."

func (w *worker) openWizard(ctx context.Context, r *room) {
	if card := r.wizard; card != nil {
		w.setWizardView(ctx, r, *card.view, true)
		return
	}
	r.clearControls()
	loading := w.controlInteraction("", r, []controlGroup{{text: actionLoadingText}})
	if !w.ensurePost(ctx, r, controlPostText, loading.props) {
		return
	}
	shown, err := w.savedWizardMessenger(ctx)
	notice := ""
	if err != nil {
		notice = wizardMessengerReadWarning
	}
	draft := wizard{messenger: shown.Mode, shownMessenger: shown, fullAccess: wizardFullAccess}
	w.showWizardStart(ctx, r, draft, w.readWizardRecents(ctx), notice)
}

func (w *worker) showWizardStart(ctx context.Context, r *room, draft wizard, recent wizardRecentList, notice string) {
	w.setWizardView(ctx, r, w.wizardStartView(r, draft, recent, notice), false)
}

func (w *worker) wizardStartView(r *room, draft wizard, recent wizardRecentList, notice string) wizardView {
	groups := w.wizardStartGroups(r, draft, recent, notice)
	return makeWizardView(struct {
		Recent     wizardRecentList
		Preference wizardMessengerChoice
	}{recent, draft.shownMessenger}, groups...)
}

func (w *worker) wizardStartGroups(r *room, draft wizard, recent wizardRecentList, notice string) []controlGroup {
	var groups []controlGroup
	if len(recent.Rows) > 0 {
		groups = append(groups, w.wizardRecentGroup(r, draft, recent))
	}
	agents := controlGroup{title: "Agents", selected: "Solo",
		text: "**New conversation** (experimental): one agent in a Sandbox, or with Partner on, a primary agent that changes files and a read-only peer that reviews and argues."}
	if draft.pair {
		agents.selected = "Pair"
		agents.text += "\nPartner is **on**: a read-only peer reviews and argues with the agent that changes files."
	}
	for _, label := range []string{"Solo", "Pair"} {
		agents.choices = append(agents.choices, choice{label, func(ctx context.Context, _ string) {
			next := draft
			next.pair = label == "Pair"
			w.showWizardStart(ctx, r, next, recent, "")
		}})
	}
	messenger := w.wizardMessengerGroup(r, draft, recent)
	refresh := "Refresh"
	text := []string{"New conversation: set the switches, then Next."}
	if recent.Warning != "" {
		text = append(text, recent.Warning)
	}
	if notice != "" {
		text = append(text, notice)
		refresh = "Retry"
	}
	navigation := controlGroup{title: "New conversation", text: strings.Join(text, "\n"), choices: []choice{
		{"Next", func(ctx context.Context, _ string) { w.chooseProfile(ctx, r, draft, "") }},
		{refresh, func(ctx context.Context, _ string) {
			shown, err := w.savedWizardMessenger(ctx)
			next := draft
			message := wizardMessengerReadWarning
			if err == nil {
				next.messenger, next.shownMessenger = shown.Mode, shown
				message = ""
			}
			w.showWizardStart(ctx, r, next, w.readWizardRecents(ctx), message)
		}},
	}}
	return append(groups, agents, messenger, navigation)
}

func (w *worker) wizardMessengerGroup(r *room, draft wizard, recent wizardRecentList) controlGroup {
	group := controlGroup{title: "Messenger"}
	switch draft.messenger {
	case session.MessengerAll:
		group.text = "Messenger is **all**: the new sandbox can exchange messages with your other sandboxes that admit it."
	case session.MessengerProject:
		group.text = "Messenger is **this project**: the new sandbox can exchange messages with your sandboxes for the same repository."
	}
	for _, option := range []struct {
		mode  session.MessengerMode
		label string
	}{
		{session.MessengerOff, "Off"}, {session.MessengerProject, "This project"}, {session.MessengerAll, "All"},
	} {
		if option.mode == draft.messenger {
			group.selected = option.label
		}
		group.choices = append(group.choices, choice{option.label, func(ctx context.Context, _ string) {
			next := draft
			message := ""
			saved, err := w.rememberWizardMessenger(ctx, draft.shownMessenger, option.mode)
			if errors.Is(err, errWizardMessengerStale) {
				message = "You changed Messenger in another wizard. It is " + wizardMessengerLabel(saved.Mode) + " now. Press again to change it."
			} else if errors.Is(err, errWizardMessengerUnverified) {
				message = "The saved Messenger setting is " + wizardMessengerLabel(saved.Mode) + ". Press again to change it."
			} else if err != nil {
				message = "The bot could not save Messenger: " + wizardMessengerLabel(option.mode) + ". Try again."
			}
			next.messenger, next.shownMessenger = saved.Mode, saved
			w.showWizardStart(ctx, r, next, recent, message)
		}})
	}
	return group
}

func (w *worker) wizardRecentGroup(r *room, manual wizard, recent wizardRecentList) controlGroup {
	group := controlGroup{title: "Recent configurations"}
	lines := []string{"Each is created as its line says, whatever the switches show."}
	for i, row := range recent.Rows {
		line := fmt.Sprintf("%d. %s", i+1, row.Summary)
		if row.Unavailable != "" {
			lines = append(lines, line+" — "+row.Unavailable)
			continue
		}
		lines = append(lines, line)
		group.choices = append(group.choices, choice{fmt.Sprintf("Create %d", i+1), func(ctx context.Context, action string) {
			w.createRoom(ctx, r, wizard{recent: &wizardRecentChoice{entry: row.Entry, manual: manual}}, action)
		}})
	}
	group.text = strings.Join(lines, "\n")
	return group
}
