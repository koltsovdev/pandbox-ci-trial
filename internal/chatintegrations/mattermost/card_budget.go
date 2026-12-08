package mattermost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// Mattermost's PostPropsMaxUserRunes leaves space for server-added props.
// The server measures the serialized JSON in runes, including escaping.
// https://github.com/mattermost/mattermost/blob/v11.7.8/server/public/model/post.go
const postPropsMaxUserRunes = 760_000

func (s *eventSender) postCard(ctx context.Context, current conversation.Conversation, event conversation.Event, card outputCard, root string) eventResult {
	identity := s.worker.answerIdentity(current, event)
	if root == "" {
		identity.props = s.rootProps(identity.props, current.ID, event.Role)
	}
	p, ok := s.boundedCardPost(identity, card)
	if !ok {
		return cardSizeRefusal()
	}
	p.RootID = root
	result := s.createPost(ctx, p, s.write, root == "")
	if root == "" && result.outcome == deliveryConfirmed && result.post.RootID == "" {
		s.rememberThread(result.post.ID, event.Role)
	}
	return eventResult{result}
}

func cardSizeRefusal() eventResult {
	return eventResult{{outcome: deliveryRefused, permanent: true, err: errors.New("post limits are too small for the Mattermost card")}}
}

func (s *eventSender) boundedCardPost(identity answerIdentity, card outputCard) (post, bool) {
	return s.fitCardPost(identity, func(width int) outputCard {
		return fitOutputCard(card, width)
	})
}

func (s *eventSender) fitCardPost(identity answerIdentity, fit func(int) outputCard) (post, bool) {
	width := min(s.postLimit-identity.prefixWidth(), postPropsMaxUserRunes)
	if width < 1 {
		return post{}, false
	}
	build := func(width int) post { return cardPost(identity, fit(width)) }
	p := build(width)
	if propsFit(p) {
		return p, true
	}
	// JSON escaping can exhaust the props limit before the visible text
	// limit. Refit with a smaller budget before the first dispatch.
	var best post
	for low, high := 1, width-1; low <= high; {
		mid := low + (high-low)/2
		candidate := build(mid)
		if propsFit(candidate) {
			best = candidate
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best, best.Props != nil
}

func propsFit(p post) bool {
	raw, err := json.Marshal(p.Props)
	return err == nil && utf8.RuneCount(raw) <= postPropsMaxUserRunes
}

// Keep the heading and share the remaining space among the body and fields.
// Short values get their full space first, so long output cannot hide input
// or small metadata. Field order stays the same.
func fitOutputCard(card outputCard, width int) outputCard {
	hasContent := card.Text != "" || len(card.Fields) > 0
	titleWidth := width
	if width > 1 && hasContent {
		titleWidth-- // keep room to show that content was cut
	}
	card.Title = cutCardText(card.Title, titleWidth)
	if card.Fallback != "" {
		card.Fallback = card.Title
	}
	width -= utf8.RuneCountInString(card.Title)

	type value struct {
		text *string
		size int
	}
	values := make([]value, 0, 1+len(card.Fields))
	if card.Text != "" {
		if width > 0 {
			values = append(values, value{&card.Text, utf8.RuneCountInString(card.Text)})
			width--
		} else {
			card.Text = ""
		}
	}
	fields := make([]cardField, 0, len(card.Fields))
	for _, field := range card.Fields {
		needed := utf8.RuneCountInString(field.Title) + 1
		if needed > width {
			continue
		}
		width -= needed
		fields = append(fields, field)
		values = append(values, value{&fields[len(fields)-1].Value, utf8.RuneCountInString(field.Value)})
	}
	card.Fields = fields
	if hasContent && len(values) == 0 && width > 0 {
		card.Text = "…"
	}

	slices.SortFunc(values, func(a, b value) int { return cmp.Compare(a.size, b.size) })
	width += len(values) // each retained value already has one rune reserved
	for i, field := range values {
		share := min(field.size, width/(len(values)-i))
		*field.text = cutCardText(*field.text, share)
		width -= share
	}
	return card
}

func cutCardText(text string, width int) string {
	if width < 1 {
		return ""
	}
	if utf8.RuneCountInString(text) <= width {
		return text
	}
	for cut := range text {
		if width == 1 {
			return text[:cut] + "…"
		}
		width--
	}
	return text
}
