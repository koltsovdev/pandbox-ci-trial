package telegram

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

func (s *Service) loadPresentation(ctx context.Context, owner string) (installation.ChatPresentation, error) {
	if s.deps.Presentation == nil {
		return (installation.ChatPresentationPatch{}).Effective(installation.ChatTelegram), nil
	}
	return s.deps.Presentation.LoadChatPresentation(ctx, owner, installation.ChatTelegram)
}

// SetPresentation asks mayWrite right before the write.
func (s *Service) SetPresentation(ctx context.Context, owner string, patch installation.ChatPresentationPatch, mayWrite func(context.Context) error) (installation.ChatPresentation, error) {
	if !patch.ValidFor(installation.ChatTelegram) {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	if s.deps.Presentation == nil {
		return installation.ChatPresentation{}, errors.New("presentation storage for Telegram is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := mayWrite(ctx); err != nil {
		return installation.ChatPresentation{}, err
	}
	prefs, err := s.deps.Presentation.SaveChatPresentation(ctx, owner, installation.ChatTelegram, patch)
	if err == nil {
		s.applyPresentation(owner, prefs)
	}
	if writeoutcome.MayHaveSaved(err) {
		s.settingsChanged()
	}
	return prefs, err
}

// The caller holds Service.mu. Readers can use the confirmed policy without
// accessing Mongo or replacing the worker and its in-flight delivery state.
func (s *Service) applyPresentation(owner string, prefs installation.ChatPresentation) {
	if w := s.worker; w != nil && w.owner == owner {
		w.presentation.Store(&prefs)
	}
}

func (w *worker) outputPresentation() installation.ChatPresentation {
	if prefs := w.presentation.Load(); prefs != nil {
		return *prefs
	}
	return (installation.ChatPresentationPatch{}).Effective(installation.ChatTelegram)
}
