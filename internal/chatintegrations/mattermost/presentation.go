package mattermost

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/installation"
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

func (s *Service) SetPresentation(ctx context.Context, owner string, patch installation.ChatPresentationPatch) (installation.ChatPresentation, error) {
	if !patch.ValidFor(installation.ChatMattermost) {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	if s.deps.Presentation == nil {
		return installation.ChatPresentation{}, errors.New("presentation storage for Mattermost is unavailable")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	prefs, err := s.deps.Presentation.SaveChatPresentation(ctx, owner, installation.ChatMattermost, patch)
	if err == nil {
		s.applyPresentation(owner, prefs)
	}
	return prefs, err
}

func (w *worker) outputPresentation() installation.ChatPresentation {
	if prefs := w.presentation.Load(); prefs != nil {
		return *prefs
	}
	return (installation.ChatPresentationPatch{}).Effective(installation.ChatMattermost)
}
