package mattermost

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"unicode/utf8"
)

func withoutIdentityOverride(props map[string]any) map[string]any {
	props = maps.Clone(props)
	delete(props, "override_username")
	delete(props, "override_icon_url")
	delete(props, "from_webhook")
	return props
}

// The original write stays confirmed in the receipt if the edit fails.
func (s *eventSender) confirmPostAuthor(ctx context.Context, sent post, result partResult, receipt *postReceipt,
	write func(context.Context, func(context.Context) error) error,
) partResult {
	if result.outcome != deliveryConfirmed || sent.Props["override_username"] == nil || result.post.authorStripped {
		return result
	}
	if s.worker.observeIdentity(sent, result.post) {
		return result
	}
	settle := func(p post) partResult {
		p.authorStripped = true
		if receipt != nil {
			receipt.confirmed = p
		}
		return partResult{outcome: deliveryConfirmed, post: p}
	}
	// The original post was acknowledged. If the optional repair can no
	// longer be verified, settle the existing post without creating a copy.
	if sent.authorFallback == "" || markedRecovery(ctx) {
		return settle(result.post)
	}
	// A process restart between the stripped POST and this repair can leave
	// that post without a byline. The pending author treatment lives in memory.
	var repaired post
	edit := func(ctx context.Context) (post, error) {
		botID := s.worker.config.BotID
		found, err := s.worker.client.readPostForProof(ctx, result.post.ID)
		if err != nil {
			if hasPostError(err, http.StatusNotFound, missingPostError) {
				return result.post, nil
			}
			return post{}, err
		}
		if botID == "" || found.ID == "" || found.ID != result.post.ID || found.UserID != botID ||
			found.ChannelID != s.channelID || found.RootID != sent.RootID {
			return post{}, errResponse
		}
		if marker := sent.Props[deliveryMarkerProp]; marker != nil && found.Props[deliveryMarkerProp] != marker {
			return post{}, errResponse
		}
		if found.DeleteAt != 0 {
			return result.post, nil
		}
		fixed := strings.TrimSpace(sent.authorFallback)
		if sent.Message != "" {
			fixed = sent.authorFallback + sent.Message
		}
		if found.Message != fixed {
			if found.Message != sent.Message || utf8.RuneCountInString(fixed) > s.postLimit {
				return post{}, errResponse
			}
			found.Props = withoutIdentityOverride(found.Props)
			if err := s.worker.client.editPost(ctx, found.ID, fixed, found.Props); err != nil {
				if errors.Is(err, statusError(http.StatusForbidden)) {
					// The exact original post is visible even if the bot cannot edit it.
					s.worker.service.deps.Logger.Warn("Mattermost refused the author line repair", "http_status", http.StatusForbidden)
					return result.post, nil
				}
				if hasPostError(err, http.StatusBadRequest, postEditTimeLimitError) {
					return result.post, nil
				}
				return post{}, err
			}
			found.Message = fixed
		}
		found.authorFallback = sent.authorFallback
		return found, nil
	}
	repaired, _, err := writePost(ctx, write, edit)
	if err != nil {
		return partResult{outcome: deliveryUnconfirmed, err: err}
	}
	return settle(repaired)
}
