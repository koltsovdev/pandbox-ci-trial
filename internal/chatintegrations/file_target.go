package chatintegrations

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// ChatFileTargets resolves one exact destination across integrated providers.
// An unknown lookup cannot rule out a second destination.
func ChatFileTargets(targets ...conversation.ChatFileTarget) conversation.ChatFileTarget {
	return func(ctx context.Context, ownerID, roomID string) (conversation.FileExportRef, int64, error) {
		var selected conversation.FileExportRef
		var limit int64
		for _, resolve := range targets {
			target, size, err := resolve(ctx, ownerID, roomID)
			if errors.Is(err, conversation.ErrNoChatFileTarget) {
				continue
			}
			if err != nil {
				return conversation.FileExportRef{}, 0, err
			}
			if selected != (conversation.FileExportRef{}) {
				return conversation.FileExportRef{}, 0, conversation.ErrAmbiguousChatFileTarget
			}
			selected, limit = target, size
		}
		if selected == (conversation.FileExportRef{}) {
			return selected, 0, conversation.ErrNoChatFileTarget
		}
		return selected, limit, nil
	}
}
