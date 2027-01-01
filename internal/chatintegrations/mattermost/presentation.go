package mattermost

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

func (s *Service) loadPresentation(ctx context.Context, owner string) (installation.ChatPresentation, error) {
	if s.deps.Presentation == nil {
		return (installation.ChatPresentationPatch{}).Effective(installation.ChatMattermost), nil
	}
	return s.deps.Presentation.LoadChatPresentation(ctx, owner, installation.ChatMattermost)
}

func (s *Service) applyPresentation(owner string, prefs installation.ChatPresentation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.worker; w != nil && w.owner == owner {
		w.presentation.Store(&prefs)
	}
}

// SetPresentation asks mayWrite right before the write.
func (s *Service) SetPresentation(ctx context.Context, owner string, patch installation.ChatPresentationPatch, mayWrite func(context.Context) error) (installation.ChatPresentation, error) {
	if !patch.ValidFor(installation.ChatMattermost) {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	if s.deps.Presentation == nil {
		return installation.ChatPresentation{}, errors.New("presentation storage for Mattermost is unavailable")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := mayWrite(ctx); err != nil {
		return installation.ChatPresentation{}, err
	}
	prefs, err := s.deps.Presentation.SaveChatPresentation(ctx, owner, installation.ChatMattermost, patch)
	if err == nil {
		s.applyPresentation(owner, prefs)
	}
	if writeoutcome.MayHaveSaved(err) {
		s.settingsChanged()
	}
	return prefs, err
}

func (w *worker) outputPresentation() installation.ChatPresentation {
	if prefs := w.presentation.Load(); prefs != nil {
		return *prefs
	}
	return (installation.ChatPresentationPatch{}).Effective(installation.ChatMattermost)
}
