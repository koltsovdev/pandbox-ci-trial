package chatintegrations

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestChatFileTargetsKeepsOneExactProvider(t *testing.T) {
	telegram := conversation.FileExportRef{Provider: "telegram", ChannelID: "-42"}
	mattermost := conversation.FileExportRef{Provider: "mattermost", ChannelID: "channel"}
	unavailable := errors.New("provider unavailable")
	resolver := func(target conversation.FileExportRef, err error) conversation.ChatFileTarget {
		return func(_ context.Context, owner, room string) (conversation.FileExportRef, int64, error) {
			if owner != "owner" || room != "room" {
				t.Fatal("target lookup lost owner or conversation scope")
			}
			return target, 10, err
		}
	}
	missing := resolver(conversation.FileExportRef{}, conversation.ErrNoChatFileTarget)
	telegramTarget, mattermostTarget := resolver(telegram, nil), resolver(mattermost, nil)
	for _, tc := range []struct {
		name        string
		left, right conversation.ChatFileTarget
		want        conversation.FileExportRef
		err         error
	}{
		{"telegram", missing, telegramTarget, telegram, nil},
		{"mattermost", mattermostTarget, missing, mattermost, nil},
		{"ambiguous", mattermostTarget, telegramTarget, conversation.FileExportRef{}, conversation.ErrAmbiguousChatFileTarget},
		{"lookup failed", resolver(conversation.FileExportRef{}, unavailable), telegramTarget, conversation.FileExportRef{}, unavailable},
		{"neither", missing, missing, conversation.FileExportRef{}, conversation.ErrNoChatFileTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, limit, err := ChatFileTargets(tc.left, tc.right)(t.Context(), "owner", "room")
			if target != tc.want || !errors.Is(err, tc.err) || tc.err == nil && limit != 10 {
				t.Fatalf("target %+v, limit %d, error %v", target, limit, err)
			}
		})
	}
}
