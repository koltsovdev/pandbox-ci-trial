package mattermost

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	errWizardMessengerStale      = errors.New("the Messenger preference changed since the pressed wizard view")
	errWizardMessengerUnverified = errors.New("the pressed wizard view had no confirmed Messenger preference")
)

type wizardMessengerChoice struct {
	Mode      session.MessengerMode
	Revision  uint64
	Confirmed bool
}

func (w *worker) savedWizardMessenger(ctx context.Context) (wizardMessengerChoice, error) {
	w.service.configMu.Lock()
	defer w.service.configMu.Unlock()
	config, err := w.wizardConfig(ctx)
	if err != nil {
		return wizardMessengerChoice{Mode: session.MessengerOff}, err
	}
	return w.wizardMessengerChoice(config), err
}

func (w *worker) rememberWizardMessenger(ctx context.Context, shown wizardMessengerChoice, mode session.MessengerMode) (wizardMessengerChoice, error) {
	w.service.configMu.Lock()
	defer w.service.configMu.Unlock()
	config, err := w.wizardConfig(ctx)
	current := w.wizardMessengerChoice(config)
	if err != nil {
		return shown, err
	}
	if !shown.Confirmed {
		return current, errWizardMessengerUnverified
	}
	if current != shown {
		return current, errWizardMessengerStale
	}
	config.WizardMessenger = string(mode)
	if err := w.service.save(ctx, w.owner, config); err != nil {
		// A lost write acknowledgement must not hide a choice that was saved.
		if saved, readErr := w.wizardConfig(ctx); readErr != nil || saved.WizardMessenger != string(mode) {
			return shown, err
		}
	}
	w.wizardMessengerRevision++
	return w.wizardMessengerChoice(config), nil
}

func (w *worker) wizardMessengerChoice(config credentials.MattermostConfig) wizardMessengerChoice {
	mode := session.MessengerMode(config.WizardMessenger)
	if mode == "" {
		mode = session.MessengerOff
	}
	return wizardMessengerChoice{Mode: mode, Revision: w.wizardMessengerRevision, Confirmed: true}
}

// The caller holds configMu. A retired worker must never edit its replacement.
func (w *worker) wizardConfig(ctx context.Context) (credentials.MattermostConfig, error) {
	if w.service.deps.Credentials == nil {
		return credentials.MattermostConfig{}, ErrNotConfigured
	}
	config, err := w.service.config(ctx, w.owner)
	if err != nil {
		return credentials.MattermostConfig{}, err
	}
	if owner := w.boundUser(); owner == "" || owner != config.BoundUserID || !sameBotConfiguration(w.config, config) {
		return credentials.MattermostConfig{}, ErrActionForbidden
	}
	return config, nil
}
