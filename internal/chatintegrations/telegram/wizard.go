package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

type wizardView struct {
	text          string
	rows          [][]choice
	key           string
	styleSelected bool
	refresh       func(context.Context) wizardView
}

type roomDraft struct {
	profile        environment.Profile
	repository     string
	pair           bool
	primary        conversation.AgentSpec
	peer           conversation.AgentSpec
	messenger      session.MessengerMode
	shownMessenger wizardMessengerChoice
	repoPage       wizardRepositoryPage
}

func (w *worker) openWizard(ctx context.Context, r *room) {
	if r.wizardCard != nil && r.wizardCard.postUnconfirmed {
		// Only an explicit command can start a fresh presentation after a
		// first send whose message ID we could not confirm.
		r.wizardCard.postUnconfirmed = false
	}
	if r.wizard != nil {
		w.presentWizard(ctx, r, *r.wizard)
		return
	}
	w.refreshWizardStart(ctx, r, roomDraft{})
}

func (w *worker) wizardStartOver(r *room) choice {
	return choice{"Start over", func(ctx context.Context, _ string) {
		w.refreshWizardStart(ctx, r, roomDraft{})
	}}
}

func (w *worker) refreshWizardStart(ctx context.Context, r *room, draft roomDraft) {
	shown, err := w.savedWizardMessenger(ctx)
	notice := ""
	if err != nil {
		notice = "Pandbox could not read the saved Messenger setting. Use Retry to check it again."
	} else {
		draft.messenger, draft.shownMessenger = shown.mode, shown
	}
	w.showWizardStart(ctx, r, draft, w.readWizardRecents(ctx), notice)
}

func (w *worker) showWizardStart(ctx context.Context, r *room, draft roomDraft, recent wizardRecents, notice string) {
	w.presentWizard(ctx, r, w.wizardStartView(r, draft, recent, notice))
}

func (w *worker) wizardStartView(r *room, draft roomDraft, recent wizardRecents, notice string) wizardView {
	lines, recentActions := w.wizardRecentControls(r, draft, recent)
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, "Agents", "New conversation (experimental): one agent in a Sandbox, or with Partner on, a primary agent that changes files and a read-only peer that reviews and argues.")
	if draft.pair {
		lines = append(lines, "Partner is on: a read-only peer reviews and argues with the agent that changes files.")
	}
	lines = append(lines, "", "Messenger")
	if description := wizardMessengerDescription(draft.messenger); description != "" {
		lines = append(lines, description)
	}
	lines = append(lines, "", "New conversation", "New conversation: set the switches, then Next.")
	for _, message := range []string{recent.warning, notice} {
		if message != "" {
			lines = append(lines, message)
		}
	}
	agentOptions := []choice{
		selectedWizardChoice("Solo", !draft.pair, func(ctx context.Context, _ string) {
			next := draft
			next.pair = false
			w.showWizardStart(ctx, r, next, recent, "")
		}),
		selectedWizardChoice("Pair", draft.pair, func(ctx context.Context, _ string) {
			next := draft
			next.pair = true
			w.showWizardStart(ctx, r, next, recent, "")
		}),
	}
	messenger := make([]choice, 0, 3)
	for _, mode := range []session.MessengerMode{session.MessengerOff, session.MessengerProject, session.MessengerAll} {
		messenger = append(messenger, selectedWizardChoice(wizardMessengerLabel(mode), draft.messenger == mode, func(ctx context.Context, _ string) {
			next := draft
			saved, err := w.rememberWizardMessenger(ctx, draft.shownMessenger, mode)
			message := ""
			switch {
			case errors.Is(err, errWizardMessengerStale):
				message = "You changed Messenger in another wizard. It is " + wizardMessengerLabel(saved.mode) + " now. Press again to change it."
			case errors.Is(err, errWizardMessengerUnverified):
				message = "The saved Messenger setting is " + wizardMessengerLabel(saved.mode) + ". Press again to change it."
			case err != nil:
				message = "The bot could not save Messenger: " + wizardMessengerLabel(mode) + ". Try again."
			}
			if saved.confirmed {
				next.messenger, next.shownMessenger = saved.mode, saved
			}
			w.showWizardStart(ctx, r, next, recent, message)
		}))
	}
	refresh := "Refresh"
	if recent.warning != "" || notice != "" {
		refresh = "Retry"
	}
	rows := [][]choice{}
	if len(recentActions) != 0 {
		rows = append(rows, recentActions)
	}
	rows = append(rows, agentOptions, messenger, []choice{
		{"Next", func(ctx context.Context, _ string) { w.chooseProfile(ctx, r, draft, 0, "") }},
		{refresh, func(ctx context.Context, _ string) { w.refreshWizardStart(ctx, r, draft) }},
	})
	return wizardView{text: strings.Join(lines, "\n"), rows: rows, key: recent.key(), styleSelected: true}
}

func selectedWizardChoice(label string, selected bool, run func(context.Context, string)) choice {
	if selected {
		label = "✓ " + label
	}
	return choice{label, run}
}

func wizardMessengerLabel(mode session.MessengerMode) string {
	switch mode {
	case session.MessengerProject:
		return "This project"
	case session.MessengerAll:
		return "All"
	default:
		return "Off"
	}
}

func wizardMessengerDescription(mode session.MessengerMode) string {
	switch mode {
	case session.MessengerAll:
		return "Messenger is all: the new sandbox can exchange messages with your other sandboxes that admit it."
	case session.MessengerProject:
		return "Messenger is this project: the new sandbox can exchange messages with your sandboxes for the same repository."
	default:
		return ""
	}
}

func (w *worker) presentWizard(ctx context.Context, r *room, view wizardView) {
	r.stopWizardObserver()
	view.fit()
	r.wizard = &view
	if r.wizardCard == nil {
		r.wizardCard = &wizardCard{}
	}
	r.wizardCard.observerFailed = false
	next, keyboard := newWizardMenu(view)
	w.publishWizard(ctx, r, view.text, next, keyboard)
	w.updateWizardObserver(r)
}

func newWizardMenu(view wizardView) (*menu, *inlineKeyboard) {
	next, keyboard := newMenu(Link{}, "", view.rows)
	next.wizard = true
	if view.styleSelected {
		for _, row := range keyboard.Buttons {
			for i := range row {
				if strings.HasPrefix(row[i].Text, "✓ ") {
					row[i].Style = "primary"
				}
			}
		}
	}
	return next, keyboard
}

func (v *wizardView) fit() {
	if parts := splitText(v.text, textLimit-1); len(parts) > 1 {
		v.text = parts[0] + "…"
	}
}

func (w *worker) showWizardStep(ctx context.Context, r *room, draft roomDraft, text string, options ...choice) {
	w.presentWizard(ctx, r, w.wizardStep(r, draft, text, options))
}

func (w *worker) wizardStep(r *room, draft roomDraft, text string, options []choice) wizardView {
	title := "New conversation (experimental): one agent in a Sandbox."
	if draft.pair {
		title = "New pair (experimental): a primary agent that changes files and a read-only peer that reviews and argues."
	}
	text = title + "\n" + text
	if draft.messenger.Enabled() {
		text += "\nMessenger: " + wizardMessengerLabel(draft.messenger)
	}
	rows := make([][]choice, 0, len(options)+1)
	for _, option := range options {
		rows = append(rows, []choice{option})
	}
	rows = append(rows, []choice{w.wizardStartOver(r)})
	return wizardView{text: text, rows: rows}
}
