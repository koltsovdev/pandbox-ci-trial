package mongodb

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// SaveSessionRecap fences asynchronous model results to the original runtime
// and terminal binding. Runtime observation updates never overwrite this field.
func (s *Store) SaveSessionRecap(ctx context.Context, sandbox session.Record, target *terminal.Record, value *recap.Record) (bool, error) {
	unlock := s.lockRecap(sandbox.ID)
	defer unlock()
	return s.saveSessionRecap(ctx, sandbox, target, value)
}

func (s *Store) saveSessionRecap(ctx context.Context, sandbox session.Record, target *terminal.Record, value *recap.Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if value == nil || value.Summary == "" || recap.Normalize(value.Summary) != value.Summary {
		return false, session.ErrInvalidInput
	}
	filter := recapSandboxFilter(sandbox)
	if target == nil {
		result, err := s.lifecycleCollection().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"recap": value}, "$inc": bson.M{"view_revision": 1}})
		if err != nil || result.ModifiedCount != 1 {
			return false, err
		}
		s.cancelRecapHeaders(sandbox.ID)
		return true, nil
	}
	if err := s.lifecycleCollection().FindOne(ctx, filter).Err(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(TerminalsCollection).UpdateOne(ctx, recapTerminalFilter(sandbox, *target), bson.M{"$set": bson.M{"recap": value}, "$inc": bson.M{"recap_revision": 1}})
	return err == nil && result.ModifiedCount == 1, err
}

// AdvanceRecapCadence updates the private checkpoint without changing the
// visible recap or invalidating an in-flight header.
func (s *Store) AdvanceRecapCadence(ctx context.Context, sandbox session.Record, target *terminal.Record, room *recap.ConversationSource, previous *recap.Record, next recap.Cadence) (bool, error) {
	unlock := s.lockRecap(sandbox.ID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if previous == nil || previous.Cadence == nil || next.Count <= previous.Cadence.Count || next.LastCompleted == "" {
		return false, session.ErrInvalidInput
	}
	if room != nil {
		current, err := s.RecapConversationSource(ctx, sandbox.OwnerID, sandbox.ID)
		if err != nil || current != *room || current.Stopping {
			return false, err
		}
	}
	filter := recapSandboxFilter(sandbox)
	collection := s.lifecycleCollection()
	if target != nil {
		if err := collection.FindOne(ctx, filter).Err(); err != nil {
			return false, err
		}
		collection = s.database.Collection(TerminalsCollection)
		filter = recapTerminalFilter(sandbox, *target)
	}
	filter["recap.thread_id"] = previous.ThreadID
	filter["recap.updated_at"] = previous.UpdatedAt
	filter["recap.cadence.count"] = previous.Cadence.Count
	filter["recap.cadence.last_completed"] = previous.Cadence.LastCompleted
	result, err := collection.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"recap.cadence": next}})
	return err == nil && result.ModifiedCount == 1, err
}

func recapSandboxFilter(sandbox session.Record) bson.M {
	filter := bson.M{"_id": sandbox.ID, "owner_id": sandbox.OwnerID, "runtime_incarnation": sandbox.RuntimeIncarnation,
		"runtime_reachable": true, "status": bson.M{"$in": bson.A{session.StateReady, session.StateRunning}},
		"lifecycle.pending_delete": bson.M{"$exists": false}, "lifecycle.delete": bson.M{"$exists": false},
		"task_description": bson.M{"$in": bson.A{"", nil}}}
	if sandbox.IsHeadless() {
		filter["recap_enabled"] = bson.M{"$ne": false}
		filter["recap_setting_revision"] = recapSettingRevision(sandbox.RecapSettingRevision)
		for key, value := range selectionRevisionFilter(sandbox.AgentSelectionRevision) {
			filter[key] = value
		}
	}
	return filter
}

func recapTerminalFilter(sandbox session.Record, target terminal.Record) bson.M {
	return bson.M{"_id": target.ID, "owner_id": sandbox.OwnerID, "session_id": sandbox.ID, "state": terminal.StateRunning,
		"generation": target.Generation, "runtime_incarnation": target.RuntimeIncarnation, "agent.binding": target.Agent.Binding,
		"recap_enabled": bson.M{"$ne": false}, "recap_setting_revision": recapSettingRevision(target.RecapSettingRevision)}
}
