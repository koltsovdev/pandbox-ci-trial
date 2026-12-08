package telegram

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	errWizardMessengerStale      = errors.New("the saved Messenger setting changed")
	errWizardMessengerUnverified = errors.New("the previous Messenger setting was not verified")
)

type wizardMessengerChoice struct {
	mode      session.MessengerMode
	revision  uint64
	confirmed bool
}

func (w *worker) savedWizardMessenger(ctx context.Context) (wizardMessengerChoice, error) {
	s := w.service
	s.mu.Lock()
	defer s.mu.Unlock()
	config, err := w.wizardConfig(ctx)
	if err != nil {
		return wizardMessengerChoice{mode: session.MessengerOff}, err
	}
	return w.wizardMessengerChoice(config), nil
}

func (w *worker) rememberWizardMessenger(ctx context.Context, shown wizardMessengerChoice, mode session.MessengerMode) (wizardMessengerChoice, error) {
	s := w.service
	s.mu.Lock()
	defer s.mu.Unlock()
	config, err := w.wizardConfig(ctx)
	if err != nil {
		return shown, err
	}
	actual := w.wizardMessengerChoice(config)
	if !shown.confirmed {
		return actual, errWizardMessengerUnverified
	}
	if actual != shown {
		return actual, errWizardMessengerStale
	}
	if actual.mode == mode {
		return actual, nil
	}
	config.WizardMessenger = string(mode)
	if err := s.save(ctx, w.owner, config); err != nil {
		saved, readErr := w.wizardConfig(ctx)
		if readErr != nil {
			return actual, err
		}
		if wizardMessengerMode(saved.WizardMessenger) != mode {
			return w.wizardMessengerChoice(saved), err
		}
	}
	w.wizardMessengerRevision++
	return w.wizardMessengerChoice(config), nil
}

func (w *worker) wizardMessengerChoice(config credentials.TelegramConfig) wizardMessengerChoice {
	return wizardMessengerChoice{mode: wizardMessengerMode(config.WizardMessenger), revision: w.wizardMessengerRevision, confirmed: true}
}

// The caller holds service.mu so a retired worker cannot replace its successor's config.
func (w *worker) wizardConfig(ctx context.Context) (credentials.TelegramConfig, error) {
	s := w.service
	if s.deps.Credentials == nil || s.worker != w || w.ctx.Err() != nil || w.bound.Load() == 0 {
		return credentials.TelegramConfig{}, ErrNotConfigured
	}
	config, _, err := s.config(ctx, w.owner)
	if err == nil && (config.BotID != w.config.BotID || config.BotToken != w.config.BotToken || config.BoundUserID != w.bound.Load()) {
		err = ErrNotConfigured
	}
	return config, err
}

func wizardMessengerMode(value string) session.MessengerMode {
	switch session.MessengerMode(value) {
	case session.MessengerProject, session.MessengerAll:
		return session.MessengerMode(value)
	default:
		return session.MessengerOff
	}
}
