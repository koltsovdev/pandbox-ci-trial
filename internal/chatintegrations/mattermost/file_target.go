package mattermost

import (
	"context"
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func (s *Service) boundChatWorker(ownerID string) (*worker, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.worker
	if w == nil || w.owner != ownerID || w.ctx.Err() != nil || !w.bound.Matches(w.scope, w.bound.UserID) {
		return nil, ""
	}
	return w, w.bound.UserID
}

// CanOfferChatFileTool is checked when an execution starts. A chat room's
// conversation can start before its channel link has been inserted.
func (s *Service) CanOfferChatFileTool(ownerID string) bool {
	w, _ := s.boundChatWorker(ownerID)
	return w != nil
}

func (s *Service) ResolveChatFileTarget(ctx context.Context, ownerID, conversationID string) (conversation.FileExportRef, int64, error) {
	w, owner := s.boundChatWorker(ownerID)
	if w == nil {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	links, err := s.deps.Links.MattermostConversationLinks(ctx, w.server, conversationID)
	if err != nil {
		return conversation.FileExportRef{}, 0, err
	}
	switch len(links) {
	case 0:
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	case 1:
	default:
		return conversation.FileExportRef{}, 0, conversation.ErrAmbiguousChatFileTarget
	}
	link := links[0]
	allowed, err := w.roomMembership(ctx, link.ChannelID, owner)
	if !allowed {
		if err == nil || errors.Is(err, statusError(http.StatusNotFound)) ||
			errors.Is(err, statusError(http.StatusForbidden)) || errors.Is(err, statusError(http.StatusUnauthorized)) {
			err = conversation.ErrNoChatFileTarget
		}
		return conversation.FileExportRef{}, 0, err
	}
	config, err := w.client.clientConfig(ctx)
	if err != nil {
		return conversation.FileExportRef{}, 0, err
	}
	if config.fileAttachmentsDisabled {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	checkpoint, err := s.deps.Links.MattermostCheckpoint(ctx, link)
	if errors.Is(err, delivery.ErrLinkChanged) {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	if err != nil || !checkpoint.Seeded || checkpoint.Generation == "" || !w.authorized(owner) {
		if err == nil {
			err = conversation.ErrNoChatFileTarget
		}
		return conversation.FileExportRef{}, 0, err
	}
	return conversation.FileExportRef{Provider: credentials.MattermostKind, Instance: w.scope.ID,
		ChannelID: link.ChannelID, LinkGeneration: checkpoint.Generation}, config.fileLimit, nil
}
