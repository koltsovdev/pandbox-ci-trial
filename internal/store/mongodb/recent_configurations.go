package mongodb

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// RecentConfigurationsCollection holds each owner's recent successful
// conversation configurations: one document per owner and
// configuration identity, from its latest success. Nothing expires it, and
// a conversation's stop or delete leaves it.
const RecentConfigurationsCollection = "conversation_recent_configurations"
const RecentAgentModelsCollection = "recent_agent_models"

// recentConfigurationsOrder is the owner's list order: newest success first.
const recentConfigurationsOrder = "owner_succeeded_at"
const recentAgentModelLimit = 12

var _ conversation.Repository = (*Store)(nil)

type recentConfigurationDocument struct {
	// ID is "<owner>/<configuration key>": one entry per configuration.
	ID             string                     `bson:"_id"`
	OwnerID        string                     `bson:"owner_id"`
	Configuration  conversation.Configuration `bson:"configuration"`
	SucceededAt    time.Time                  `bson:"succeeded_at"`
	ConversationID string                     `bson:"conversation_id"`
}

func recentConfigurationsSort() bson.D {
	return bson.D{{Key: "succeeded_at", Value: -1}, {Key: "conversation_id", Value: -1}}
}

// RecordConfiguration replaces the owner's entry of the configuration only
// when the stored one is from an earlier success: the upsert's filter
// matches no newer or equal entry, and its insert then hits the entry's _id
// (a duplicate key), which is that entry staying. A duplicate key on the
// first attempt may also be a racing first write of the same configuration
// that inserted first (the server retries no upsert with this filter): the
// update is tried once more against that entry. Then entries past the
// owner's newest RecentConfigurationLimit are removed; a failed removal
// leaves them to the next write (the list reads only the newest).
func (s *Store) RecordConfiguration(ctx context.Context, e conversation.RecentConfiguration) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	collection := s.database.Collection(RecentConfigurationsCollection)
	at := e.SucceededAt.UTC().Truncate(time.Millisecond)
	document := recentConfigurationDocument{ID: e.OwnerID + "/" + e.Key, OwnerID: e.OwnerID, Configuration: e.Configuration, SucceededAt: at, ConversationID: e.ConversationID}
	filter := bson.M{"_id": document.ID, "$or": bson.A{
		bson.M{"succeeded_at": bson.M{"$lt": at}},
		bson.M{"succeeded_at": at, "conversation_id": bson.M{"$lt": e.ConversationID}},
	}}
	update := bson.M{"$set": bson.M{"owner_id": document.OwnerID, "configuration": document.Configuration,
		"succeeded_at": document.SucceededAt, "conversation_id": document.ConversationID}}
	_, err := collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		_, err = collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	}
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return err
	}
	for _, participant := range e.Configuration.Participants {
		agent := participant.Agent
		selection := session.AgentSelection{Kind: agent.Kind, Model: agent.Model, Effort: agent.Effort}
		if !selection.Valid() {
			continue
		}
		if err := s.RecordRecentAgentModel(ctx, e.OwnerID, session.RecentAgentModel{
			AgentSelection: selection, SucceededAt: e.SucceededAt, SourceID: e.ConversationID,
		}); err != nil {
			return err
		}
	}
	s.pruneRecentConfigurations(ctx, e.OwnerID)
	return nil
}

// pruneRecentConfigurations removes the owner's entries past the newest
// RecentConfigurationLimit.
func (s *Store) pruneRecentConfigurations(ctx context.Context, owner string) {
	if older, err := s.olderRecentConfigurations(ctx, owner); err == nil {
		s.deleteUnchangedRecentConfigurations(ctx, older)
	}
}

// recentConfigurationVersion is one entry as a prune observed it: its ID
// and the success it held then.
type recentConfigurationVersion struct {
	ID             string    `bson:"_id"`
	SucceededAt    time.Time `bson:"succeeded_at"`
	ConversationID string    `bson:"conversation_id"`
}

// olderRecentConfigurations lists the owner's entries past the newest
// RecentConfigurationLimit, with the success each held.
func (s *Store) olderRecentConfigurations(ctx context.Context, owner string) ([]recentConfigurationVersion, error) {
	cursor, err := s.database.Collection(RecentConfigurationsCollection).Find(ctx, bson.M{"owner_id": owner},
		options.Find().SetSort(recentConfigurationsSort()).SetSkip(conversation.RecentConfigurationLimit).
			SetProjection(bson.M{"_id": 1, "succeeded_at": 1, "conversation_id": 1}))
	if err != nil {
		return nil, err
	}
	var older []recentConfigurationVersion
	err = cursor.All(ctx, &older)
	return older, err
}

// deleteUnchangedRecentConfigurations deletes each observed entry only while
// it still holds the success it was observed with: an entry a newer success
// refreshed meanwhile (moved to the top) stays. One that did not change can
// only have fallen further down, so it is still past the newest five.
func (s *Store) deleteUnchangedRecentConfigurations(ctx context.Context, older []recentConfigurationVersion) {
	if len(older) == 0 {
		return
	}
	unchanged := bson.A{}
	for _, v := range older {
		unchanged = append(unchanged, bson.M{"_id": v.ID, "succeeded_at": v.SucceededAt, "conversation_id": v.ConversationID})
	}
	_, _ = s.database.Collection(RecentConfigurationsCollection).DeleteMany(ctx, bson.M{"$or": unchanged})
}

func (s *Store) RecentConfigurations(ctx context.Context, owner string, limit int) ([]conversation.RecentConfiguration, error) {
	if limit <= 0 || limit > conversation.RecentConfigurationLimit {
		limit = conversation.RecentConfigurationLimit
	}
	cursor, err := s.database.Collection(RecentConfigurationsCollection).Find(ctx, bson.M{"owner_id": owner},
		options.Find().SetSort(recentConfigurationsSort()).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	documents := []recentConfigurationDocument{}
	if err := cursor.All(ctx, &documents); err != nil {
		return nil, err
	}
	entries := make([]conversation.RecentConfiguration, 0, len(documents))
	for _, document := range documents {
		entries = append(entries, conversation.RecentConfiguration{OwnerID: document.OwnerID, Configuration: document.Configuration,
			SucceededAt: document.SucceededAt.UTC(), ConversationID: document.ConversationID})
	}
	return entries, nil
}

func recentAgentModelID(owner, kind string) string { return owner + "/" + kind }

func (s *Store) RecordRecentAgentModel(ctx context.Context, owner string, model session.RecentAgentModel) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if owner == "" || model.SourceID == "" || model.SucceededAt.IsZero() || !model.Valid() {
		return session.ErrInvalidInput
	}
	model.SucceededAt = model.SucceededAt.UTC().Truncate(time.Millisecond)
	prior := bson.M{"$ifNull": bson.A{"$models", bson.A{}}}
	ordered := bson.M{"$sortArray": bson.M{
		"input":  bson.M{"$concatArrays": bson.A{prior, bson.M{"$literal": bson.A{model}}}},
		"sortBy": bson.D{{Key: "succeeded_at", Value: -1}, {Key: "source_id", Value: -1}, {Key: "model", Value: 1}, {Key: "effort", Value: 1}},
	}}
	unique := bson.M{"$reduce": bson.M{"input": ordered, "initialValue": bson.A{}, "in": bson.M{
		"$cond": bson.A{bson.M{"$in": bson.A{"$$this.model", "$$value.model"}}, "$$value",
			bson.M{"$concatArrays": bson.A{"$$value", bson.A{"$$this"}}}},
	}}}
	update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
		"owner_id": bson.M{"$literal": owner}, "models": bson.M{"$slice": bson.A{unique, recentAgentModelLimit}},
	}}}}
	collection := s.database.Collection(RecentAgentModelsCollection)
	filter := bson.M{"_id": recentAgentModelID(owner, model.Kind)}
	_, err := collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		_, err = collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	}
	return err
}

func (s *Store) RecentAgentModels(ctx context.Context, owner string) ([]session.RecentAgentModel, error) {
	ids := make([]string, 0, len(agents.Kinds()))
	for _, kind := range agents.Kinds() {
		ids = append(ids, recentAgentModelID(owner, kind))
	}
	cursor, err := s.database.Collection(RecentAgentModelsCollection).Find(ctx, bson.M{"_id": bson.M{"$in": ids}, "owner_id": owner})
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Models []session.RecentAgentModel `bson:"models"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	models := []session.RecentAgentModel{}
	for _, row := range rows {
		models = append(models, row.Models...)
	}
	slices.SortFunc(models, func(a, b session.RecentAgentModel) int {
		if byTime := b.SucceededAt.Compare(a.SucceededAt); byTime != 0 {
			return byTime
		}
		if bySource := cmp.Compare(b.SourceID, a.SourceID); bySource != 0 {
			return bySource
		}
		if byProvider := cmp.Compare(a.Kind, b.Kind); byProvider != 0 {
			return byProvider
		}
		return cmp.Compare(a.Model, b.Model)
	})
	return models, nil
}

func recentConfigurationValidator() bson.M {
	return jsonSchema([]string{"owner_id", "configuration", "succeeded_at", "conversation_id"}, bson.M{
		"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "conversation_id": bson.M{"bsonType": "string", "minLength": 1},
		"succeeded_at": bson.M{"bsonType": "date"},
		// One participant, or two in a pair.
		"configuration": bson.M{"bsonType": "object", "required": bson.A{"profile_id", "participants"}, "properties": bson.M{
			"participants": bson.M{"bsonType": "array", "minItems": 1, "maxItems": 2},
		}},
	})
}

// The old Manager validates every quick-start row on rollback. Keep the model
// list in its own collection within the recents store so both can start.
func recentAgentModelValidator() bson.M {
	return jsonSchema([]string{"owner_id", "models"}, bson.M{
		"owner_id": bson.M{"bsonType": "string", "minLength": 1},
		"models": bson.M{"bsonType": "array", "maxItems": recentAgentModelLimit, "items": bson.M{
			"bsonType": "object", "required": bson.A{"kind", "model", "effort", "succeeded_at", "source_id"},
		}},
	})
}
