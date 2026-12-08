package mattermost

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// InputPosition marks the settled prefix of the channel's provider stream.
type InputPosition conversation.MattermostInputPosition

func (pos InputPosition) passed(p post) bool {
	return p.CreateAt < pos.CreateAt || p.CreateAt == pos.CreateAt && p.ID <= pos.PostID
}

func (pos InputPosition) advance(p post) InputPosition {
	after := pos.After
	if p.CreateAt > pos.CreateAt {
		after = pos.PostID
	}
	return InputPosition{CreateAt: p.CreateAt, PostID: p.ID, After: after}
}

func (pos InputPosition) anchor() string {
	if pos.After != "" {
		return pos.After
	}
	return pos.PostID
}

type InputPositions interface {
	MattermostInputPosition(context.Context, Link, string) (*InputPosition, error)
	AdvanceMattermostInputPosition(context.Context, Link, string, *InputPosition, InputPosition) (bool, error)
}
