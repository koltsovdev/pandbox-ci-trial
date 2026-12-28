package conversation

import (
	"context"
	"slices"
)

// MobileFeedState takes only the live evidence needed for tool liveness.
// A stored list of active tools can survive a restart and proves nothing
// about a reader in this process. No conversation is started for a read.
func (s *Service) MobileFeedState(ctx context.Context, ownerID, id string) *Conversation {
	r := s.runner(id)
	if r == nil {
		return nil
	}
	var state Conversation
	err := r.call(ctx, func() error {
		if r.confirmed.OwnerID != ownerID || r.fenced || r.closing() {
			return ErrNotFound
		}
		state.EventSeq = r.confirmed.EventSeq
		for _, a := range r.confirmed.Participants {
			if _, _, ok := r.currentReader(a.Role, a.Generation, a.ExecutionID); !ok || a.Stream == nil {
				continue
			}
			stream := *a.Stream
			state.Participants = append(state.Participants, Participant{Role: a.Role, ExecutionID: a.ExecutionID, Generation: a.Generation, Stream: &stream, ActiveTools: slices.Clone(a.ActiveTools), ToolsOverflow: a.ToolsOverflow})
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return &state
}
