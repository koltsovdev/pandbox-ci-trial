package mongodb

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// OnEventsRemoved sets who is told of a sandbox whose conversation lost its
// oldest events to the limit: some of them may have been unread. It may be
// set while the keeper runs.
func (k *HistoryKeeper) OnEventsRemoved(removed func(ownerID, sessionID string)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.removed = removed
}

// tellRemoved reports the sandbox of a conversation whose floor was raised,
// or may have been: a failed removal can leave it raised. Nothing depends on
// the signal but the time the list takes: its next full refresh is right
// without it.
func (k *HistoryKeeper) tellRemoved(ctx context.Context, conversationID string) {
	k.mu.Lock()
	removed := k.removed
	k.mu.Unlock()
	if removed == nil {
		return
	}
	ownerID, sessionID, err := k.store.conversationSandbox(ctx, conversationID)
	if err != nil {
		if ctx.Err() == nil {
			k.logger.Warn("the session list was not told of removed history", "conversation_id", conversationID, "error", err)
		}
		return
	}
	removed(ownerID, sessionID)
}

func (s *Store) conversationSandbox(ctx context.Context, id string) (ownerID, sessionID string, err error) {
	var record conversation.Conversation
	err = s.database.Collection(ConversationsCollection).FindOne(ctx, bson.M{"_id": id},
		options.FindOne().SetProjection(bson.M{"owner_id": 1, "session_id": 1})).Decode(&record)
	return record.OwnerID, record.SessionID, err
}
