package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/integrations"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// SubscriptionLimitsCollection holds the last usage measurement of each
// owner's agent subscription, apart from the credentials it belongs to.
const SubscriptionLimitsCollection = "subscription_limits"

func subscriptionLimitsID(ownerID, agentKind string) (bson.D, error) {
	if ownerID == "" || agentKind == "" {
		return nil, errors.New("subscription limits require an owner and an agent")
	}
	return bson.D{{Key: "owner_id", Value: ownerID}, {Key: "agent", Value: agentKind}}, nil
}

func (s *Store) LoadSubscriptionLimits(ctx context.Context, ownerID, agentKind string) (integrations.SubscriptionLimits, error) {
	var limits integrations.SubscriptionLimits
	id, err := subscriptionLimitsID(ownerID, agentKind)
	if err != nil {
		return limits, err
	}
	err = s.database.Collection(SubscriptionLimitsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&limits)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return integrations.SubscriptionLimits{}, nil
	}
	return limits, err
}

func (s *Store) SaveSubscriptionLimits(ctx context.Context, ownerID, agentKind string, limits integrations.SubscriptionLimits) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	id, err := subscriptionLimitsID(ownerID, agentKind)
	if err != nil {
		return err
	}
	_, err = s.database.Collection(SubscriptionLimitsCollection).ReplaceOne(ctx, bson.M{"_id": id}, limits, options.Replace().SetUpsert(true))
	return err
}

func (s *Store) DeleteSubscriptionLimits(ctx context.Context, ownerID, agentKind string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	id, err := subscriptionLimitsID(ownerID, agentKind)
	if err != nil {
		return err
	}
	_, err = s.database.Collection(SubscriptionLimitsCollection).DeleteOne(ctx, bson.M{"_id": id})
	return err
}

func subscriptionLimitsValidator() bson.M {
	integer := bson.A{"int", "long"}
	return jsonSchema([]string{"account", "measured_at", "windows"}, bson.M{
		"account":     bson.M{"bsonType": "string", "minLength": 1},
		"plan":        bson.M{"bsonType": "string"},
		"measured_at": bson.M{"bsonType": "date"},
		"windows": bson.M{"bsonType": "array", "items": bson.M{
			"bsonType": "object", "required": bson.A{"duration_minutes", "used_percent", "resets_at", "measured_at"}, "properties": bson.M{
				"scope":            bson.M{"bsonType": "string"},
				"duration_minutes": bson.M{"bsonType": integer, "minimum": 1},
				"used_percent":     bson.M{"bsonType": integer, "minimum": 0, "maximum": 100},
				"resets_at":        bson.M{"bsonType": "date"},
				"measured_at":      bson.M{"bsonType": "date"},
			}}},
	})
}
