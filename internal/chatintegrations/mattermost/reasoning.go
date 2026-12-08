package mattermost

import (
	"context"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// Keep mentions, Markdown links and embeds inert in card text. Mattermost
// stores attachments in post props, whose JSONB storage also rejects NUL.
var cardPlainText = strings.NewReplacer(
	"@", "@\u200b", "\x00", "", "\\", "\\\\", "<", "\\<", ">", "\\>",
	"[", "\\[", "]", "\\]", "!", "\\!", "`", "\\`",
)

func (s *eventSender) postReasoning(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	root := s.placement.ThinkingAnchor(event.AnchorEvent())
	text := cardPlainText.Replace(eventText(event, "text"))
	if strings.TrimSpace(text) == "" {
		return nil
	}
	card := newOutputCard("Thinking", cardInfo)
	card.Text = text

	result := s.postCard(ctx, current, event, card, root)
	if root != "" && len(result) == 1 && result[0].outcome == deliveryRefused &&
		hasPostError(result[0].err, http.StatusBadRequest, invalidRootError) {
		if err := s.checkLink(ctx); err != nil {
			return eventResult{{outcome: deliveryUnconfirmed, err: err}}
		}
		_, err := s.worker.client.getPost(ctx, root)
		if hasPostError(err, http.StatusNotFound, missingPostError) {
			s.placement.BreakThinking()
			s.forgetAnchor(event.Role, root)
			// The previous write was rejected before it could create a post.
			// Keep the same event marker for either placement.
			result = s.postCard(ctx, current, event, card, "")
		} else if err != nil {
			return eventResult{{outcome: deliveryUnconfirmed, err: err}}
		}
	}
	if len(result) == 1 && result[0].outcome == deliveryConfirmed && result[0].post.RootID == "" &&
		result[0].post.ID != "" && event.Role.Valid() {
		id := result[0].post.ID
		s.placement.SetThinkingAnchor(event.AnchorEvent(), id)
		s.rememberThread(id, event.Role)
	}
	return result
}
