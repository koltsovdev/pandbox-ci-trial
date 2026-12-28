package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// RecentConfigurationLimit is how many of an owner's recent configurations
// V1 keeps and lists.
const RecentConfigurationLimit = 5

// Configuration is the settings a quick start repeats, including the profile revision, release and
// access exactly as requested, the repository and the participants in
// order. The task, the sandbox and native conversation IDs are not part of
// it: a quick start is a new conversation.
type Configuration struct {
	ProfileID       string `bson:"profile_id" json:"profile_id"`
	ProfileRevision int64  `bson:"profile_revision" json:"profile_revision"`
	// ReleaseID is "" when the create pinned no release.
	ReleaseID       string `bson:"release_id" json:"release_id"`
	AgentFullAccess bool   `bson:"agent_full_access" json:"agent_full_access"`
	// RepositoryID is "" when the create asked for none.
	RepositoryID string `bson:"repository_id" json:"repository_id"`
	// Messenger is the create request's Messenger choice. It defaults to false for older records.
	Messenger      bool   `bson:"messenger,omitempty" json:"messenger"`
	MessengerScope string `bson:"messenger_scope,omitempty" json:"messenger_scope,omitempty"`
	// AskQuestions is the create request's choice; absent when off.
	AskQuestions bool `bson:"ask_questions,omitempty" json:"ask_questions,omitempty"`
	// Participants: primary, or primary and peer, as in the create.
	Participants []ConfiguredParticipant `bson:"participants" json:"participants"`
}

// ConfiguredParticipant is one participant of a Configuration, in the shape
// of a create's participant.
type ConfiguredParticipant struct {
	Role  Role      `bson:"role" json:"role"`
	Agent AgentSpec `bson:"agent" json:"agent"`
}

// RecentConfiguration is one entry of an owner's recent configurations: one
// per distinct configuration (Key), from its latest success.
type RecentConfiguration struct {
	OwnerID string `json:"-"`
	// Key is the configuration's identity (Configuration.key).
	Key string `json:"-"`
	Configuration
	// SucceededAt is when the latest conversation of this configuration
	// became active through sandbox_ready; ConversationID is that one.
	SucceededAt    time.Time `json:"succeeded_at"`
	ConversationID string    `json:"-"`
}

// ConfigurationRepository stores the owners' recent configurations.
type ConfigurationRepository interface {
	// RecordConfiguration stores the entry as its owner's entry of its Key,
	// unless the stored one is from the same or a later success (by
	// SucceededAt, then ConversationID): a repeated write changes nothing.
	// It keeps at least the owner's newest RecentConfigurationLimit entries.
	RecordConfiguration(context.Context, RecentConfiguration) error
	// RecentConfigurations lists the owner's newest entries, newest first
	// (SucceededAt, then ConversationID, descending), at most limit.
	RecentConfigurations(ctx context.Context, ownerID string, limit int) ([]RecentConfiguration, error)
}

// configuration is the request's Configuration; nil for an adoption, which
// creates no sandbox (it has no profile or repository to repeat).
func (r CreateRequest) configuration() *Configuration {
	if r.SessionID != "" {
		return nil
	}
	c := &Configuration{ProfileID: r.ProfileID, ProfileRevision: r.ProfileRevision, ReleaseID: r.ReleaseID,
		AgentFullAccess: r.AgentFullAccess, RepositoryID: r.RepositoryID, Messenger: r.Messenger, MessengerScope: r.MessengerScope, AskQuestions: r.AskQuestions}
	for index, spec := range r.specs() {
		role := Primary
		if index == 1 {
			role = Peer
		}
		c.Participants = append(c.Participants, ConfiguredParticipant{Role: role, Agent: spec})
	}
	return c
}

// key is the identity of a configuration: every field but the profile
// revision and the questions. A newer revision of the same profile is the
// same configuration, and its entry carries the revision and the choice of
// questions of its latest success. The participant count is part of it: a solo
// configuration never matches a pair.
//
// The messenger is part of it only when chosen: a configuration
// without it keeps the key a release before the option computed, so its
// next success moves its stored entry instead of adding a second one.
func (c Configuration) key() string {
	encoded, _ := json.Marshal(struct {
		ProfileID       string                  `json:"profile_id"`
		ProfileRevision int64                   `json:"profile_revision"`
		ReleaseID       string                  `json:"release_id"`
		AgentFullAccess bool                    `json:"agent_full_access"`
		RepositoryID    string                  `json:"repository_id"`
		Participants    []ConfiguredParticipant `json:"participants"`
		Messenger       bool                    `json:"messenger,omitempty"`
		MessengerScope  string                  `json:"messenger_scope,omitempty"`
	}{c.ProfileID, 0, c.ReleaseID, c.AgentFullAccess, c.RepositoryID, c.Participants, c.Messenger, c.MessengerScope})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (c *Configuration) clone() *Configuration {
	if c == nil {
		return nil
	}
	copied := *c
	copied.Participants = slices.Clone(c.Participants)
	return &copied
}

// configurationOwed reports a success whose recent-configuration entry is
// not confirmed stored yet: the conversation is not settled until it is.
func (p Conversation) configurationOwed() bool {
	return p.Configuration != nil && p.SucceededAt != nil && !p.ConfigurationRecorded
}

// succeed marks the conversation's success (active through
// sandbox_ready), saved by the transition that makes it active; its entry
// is written once that save is stored. A conversation that succeeded once
// keeps its first success, and one without a Configuration (adopted, or
// created by an earlier release) records none.
func (r *runner) succeed() {
	if r.conv.Configuration == nil || r.conv.SucceededAt != nil {
		return
	}
	at := r.now()
	r.conv.SucceededAt = &at
	r.afterSave(r.recordConfiguration)
}

// recordConfiguration writes the stored success to the owner's recent
// configurations, then saves that it did. A failed write is repeated by
// housekeeping, also after a Manager restart; a repeat changes nothing.
func (r *runner) recordConfiguration() {
	if !r.conv.configurationOwed() || r.fenced || r.dirty {
		// Only a stored success is recorded: without unsaved changes the
		// stored state holds SucceededAt (its events may still wait).
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	entry := RecentConfiguration{OwnerID: r.conv.OwnerID, Key: r.conv.Configuration.key(), Configuration: *r.conv.Configuration.clone(),
		SucceededAt: *r.conv.SucceededAt, ConversationID: r.conv.ID}
	if err := r.service.repository.RecordConfiguration(ctx, entry); err != nil {
		r.service.logger.Warn("recent configuration was not stored; retrying", "conversation_id", r.conv.ID, "error", err)
		return
	}
	r.conv.ConfigurationRecorded = true
	r.dirty = true
	r.save()
}

// RecentConfigurations lists the owner's last RecentConfigurationLimit
// distinct successful configurations, newest first. Whether a profile,
// revision or repository is still offered is the client's to check.
func (s *Service) RecentConfigurations(ctx context.Context, ownerID string) ([]RecentConfiguration, error) {
	if ownerID == "" {
		return nil, ErrInvalidInput
	}
	return s.repository.RecentConfigurations(ctx, ownerID, RecentConfigurationLimit)
}

func (s *Service) RecentAgentModels(ctx context.Context, ownerID string) ([]session.RecentAgentModel, error) {
	if ownerID == "" {
		return nil, ErrInvalidInput
	}
	store, ok := s.repository.(interface {
		RecentAgentModels(context.Context, string) ([]session.RecentAgentModel, error)
	})
	if !ok {
		return nil, nil
	}
	return store.RecentAgentModels(ctx, ownerID)
}
