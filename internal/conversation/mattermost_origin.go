package conversation

import (
	"context"
	"errors"
)

var ErrMattermostAttachRefused = errors.New("the accepted conversation cannot be attached to this Mattermost channel")

// MattermostBinding identifies the verified provider account and owner user
// on the server that owns the channel link.
type MattermostBinding struct {
	Instance  string `bson:"instance"`
	BindingID string `bson:"binding_id"`
	UserID    string `bson:"user_id"`
}

type MattermostInputPosition struct {
	CreateAt int64  `bson:"create_at"`
	PostID   string `bson:"post_id"`
	After    string `bson:"after"`
}

// MattermostOrigin is private admission metadata. Its initial positions stay
// fixed as the conversation advances, so a lost Create response cannot skip
// the events between admission and attaching the provider link.
type MattermostOrigin struct {
	MattermostBinding `bson:",inline"`
	ChannelID         string                  `bson:"channel_id"`
	DeliveredSeq      uint64                  `bson:"delivered_seq"`
	ReadPosition      MattermostInputPosition `bson:"read_position"`
}

func (origin MattermostOrigin) valid() bool {
	return origin.Instance != "" && origin.BindingID != "" && origin.UserID != "" && origin.ChannelID != "" &&
		origin.ReadPosition.CreateAt > 0 && origin.ReadPosition.PostID != "" && origin.ReadPosition.After != ""
}

func (origin MattermostOrigin) matches(stored *MattermostOrigin) bool {
	return stored != nil && origin.MattermostBinding == stored.MattermostBinding && origin.ChannelID == stored.ChannelID
}

// RetireMattermostOrigin removes the creation origin after the adapter proves
// a competing channel link. The conversation and its Create key are retained.
func (s *Service) RetireMattermostOrigin(ctx context.Context, owner, id string, expected MattermostOrigin) error {
	stored, err := s.load(ctx, owner, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored.MattermostOrigin == nil || !stored.canAttachMattermost() {
		return nil
	}
	if *stored.MattermostOrigin != expected {
		return ErrConflict
	}
	s.adopt(stored.Clone(), true)
	r, err := s.liveRunner(id)
	if err != nil {
		return err
	}
	return r.call(ctx, func() error {
		if r.conv.ID != id || r.conv.OwnerID != owner {
			return ErrConflict
		}
		if err := r.confirmMemory(); err != nil {
			return err
		}
		if r.conv.MattermostOrigin == nil || !r.conv.canAttachMattermost() {
			return nil
		}
		if *r.conv.MattermostOrigin != expected {
			return ErrConflict
		}
		r.conv.MattermostOrigin = nil
		if err := r.save(); err != nil {
			return ErrUnconfirmed
		}
		return nil
	})
}

// A room that is closing or already closed cannot be adopted from its origin.
func (p Conversation) canAttachMattermost() bool {
	return p.StopStatus == "" && (p.Status == StatusProvisioning || p.Status == StatusActive)
}
