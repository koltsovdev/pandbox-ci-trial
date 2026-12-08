package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The conversation history limit: one limit for the history of all
// conversations, set by the owner. It is soft: nothing is refused above
// it; the history keeper removes the oldest history to come back under it.
const (
	DefaultHistoryLimit int64 = 1 << 30
	MinHistoryLimit     int64 = 64 << 20
	MaxHistoryLimit     int64 = 1 << 40

	historyPolicyField = "conversation_history"
)

var (
	ErrHistoryLimitInvalid  = errors.New("invalid conversation history limit")
	ErrHistoryPolicyChanged = errors.New("conversation history settings changed")
)

// HistoryPolicy is the stored limit; revision 0 is the default never saved.
type HistoryPolicy struct {
	Revision   int64     `bson:"revision" json:"revision"`
	LimitBytes int64     `bson:"limit_bytes" json:"conversation_history_limit_bytes"`
	UpdatedAt  time.Time `bson:"updated_at,omitempty" json:"-"`
}

// HistoryPolicy reads the limit.
func (s *Store) HistoryPolicy(ctx context.Context) (HistoryPolicy, error) {
	var document struct {
		Policy *HistoryPolicy `bson:"conversation_history"`
	}
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"},
		options.FindOne().SetProjection(bson.M{historyPolicyField: 1})).Decode(&document)
	if errors.Is(err, mongo.ErrNoDocuments) || (err == nil && document.Policy == nil) {
		return HistoryPolicy{LimitBytes: DefaultHistoryLimit}, nil
	}
	if err != nil {
		return HistoryPolicy{}, fmt.Errorf("read the conversation history limit: %w", err)
	}
	return *document.Policy, nil
}

// UpdateHistoryPolicy stores a new limit when the stored revision is
// expected.
func (s *Store) UpdateHistoryPolicy(ctx context.Context, expected, limit int64) (HistoryPolicy, error) {
	if limit < MinHistoryLimit || limit > MaxHistoryLimit {
		return HistoryPolicy{}, ErrHistoryLimitInvalid
	}
	if err := s.checkMutation(); err != nil {
		return HistoryPolicy{}, err
	}
	policy := HistoryPolicy{Revision: expected + 1, LimitBytes: limit, UpdatedAt: time.Now().UTC()}
	matched, err := s.replaceInstallationSetting(ctx, historyPolicyField, expected, policy)
	if err != nil {
		return HistoryPolicy{}, fmt.Errorf("store the conversation history limit: %w", err)
	}
	if !matched {
		return HistoryPolicy{}, ErrHistoryPolicyChanged
	}
	return policy, nil
}
