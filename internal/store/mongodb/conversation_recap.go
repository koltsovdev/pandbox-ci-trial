package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) RecapConversationSource(ctx context.Context, owner, sandbox string) (recap.ConversationSource, error) {
	var room conversation.Conversation
	fields := bson.M{"stop_status": 1, "agents.role": 1, "agents.spec.kind": 1,
		"agents.generation": 1, "agents.conversation_id": 1, "agents.conversation_started": 1}
	opts := options.FindOne().SetProjection(fields).SetSort(bson.D{{Key: "_id", Value: 1}})
	err := s.database.Collection(ConversationsCollection).FindOne(ctx, openConversationFilter(owner, sandbox), opts).Decode(&room)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return recap.ConversationSource{}, nil
	}
	if err != nil {
		return recap.ConversationSource{}, err
	}
	binding := func(role conversation.Role) recap.AgentSource {
		participant := room.Participant(role)
		if participant == nil {
			return recap.AgentSource{}
		}
		source := recap.AgentSource{Kind: participant.Spec.Kind, Generation: participant.Generation}
		if participant.ConversationStarted {
			source.Thread = participant.ConversationID
		}
		return source
	}
	return recap.ConversationSource{ID: room.ID, Stopping: room.StopStatus != "",
		Primary: binding(conversation.Primary), Peer: binding(conversation.Peer)}, nil
}

// SaveConversationRecap serializes the last source check and write with
// conversation replacement and recap setting changes in the active Manager.
// An empty source also fences a legacy execution against a new chat claim.
func (s *Store) SaveConversationRecap(ctx context.Context, sandbox session.Record, expected recap.ConversationSource, value *recap.Record) (bool, error) {
	unlock := s.lockRecap(sandbox.ID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	current, err := s.RecapConversationSource(ctx, sandbox.OwnerID, sandbox.ID)
	if err != nil || current != expected || current.Stopping {
		return false, err
	}
	return s.saveSessionRecap(ctx, sandbox, nil, value)
}
