package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

// RecentConfigurations is the mobile answer of the recent configurations:
// each configuration with only the fields a device may send back in a new
// conversation, and whether it may.
type RecentConfigurations struct {
	Configurations []RecentConfiguration `json:"configurations"`
	Models         []RecentModel         `json:"models,omitempty"`
}

// RecentConfiguration is a configuration in the shape of a mobile create.
// A device repeats it on the profile's current state: no release is
// pinned and the profile revision is the current one in Repeat. Repeat
// says whether the form can be filled; when it cannot, a reason code says
// why, so the app keeps no list of forbidden fields of its own.
type RecentConfiguration struct {
	ProfileID       string                  `json:"profile_id"`
	AgentFullAccess bool                    `json:"agent_full_access"`
	RepositoryID    string                  `json:"repository_id,omitempty"`
	Messenger       bool                    `json:"messenger"`
	MessengerScope  string                  `json:"messenger_scope,omitempty"`
	AskQuestions    bool                    `json:"ask_questions,omitempty"`
	Participants    []ConfiguredParticipant `json:"participants"`
	SucceededAt     time.Time               `json:"succeeded_at"`
	Repeat          ConfigurationRepeat     `json:"repeat"`
}

type ConfiguredParticipant struct {
	Role  string          `json:"role"`
	Agent ConfiguredAgent `json:"agent"`
}

// ConfiguredAgent is a participant's agent as a create sends it.
type ConfiguredAgent struct {
	Kind        string `json:"kind"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	ServiceTier string `json:"service_tier,omitempty"`
}

// ConfigurationRepeat: Allowed means the create form can be filled; the
// create still decides. ProfileRevision, with Allowed, is the profile's
// current revision, the create's optimistic check.
type ConfigurationRepeat struct {
	Allowed         bool   `json:"allowed"`
	ReasonCode      string `json:"reason_code,omitempty"`
	ProfileRevision int64  `json:"profile_revision,omitempty"`
}

// RepeatProfileUnavailable: a configuration cannot be repeated from a
// device because its profile is archived or no longer exists. The set of
// reasons may grow.
const RepeatProfileUnavailable = "profile_unavailable"

type RecentModel struct {
	Kind        string    `json:"kind"`
	Model       string    `json:"model"`
	Effort      string    `json:"effort"`
	SucceededAt time.Time `json:"succeeded_at"`
}

// FromRecentConfigurations builds the mobile answer; profiles are the
// owner's live profiles, read once for the whole answer.
func FromRecentConfigurations(entries []conversation.RecentConfiguration, models []session.RecentAgentModel, profiles []environment.Profile) RecentConfigurations {
	current := map[string]int64{}
	for _, profile := range profiles {
		if Visible(profile) {
			current[profile.ID] = profile.Revision
		}
	}
	view := RecentConfigurations{Configurations: []RecentConfiguration{}}
	for _, entry := range entries {
		view.Configurations = append(view.Configurations, fromRecentConfiguration(entry, current))
	}
	for _, model := range models {
		view.Models = append(view.Models, RecentModel{Kind: model.Kind, Model: model.Model, Effort: model.Effort, SucceededAt: model.SucceededAt})
	}
	return view
}

func fromRecentConfiguration(entry conversation.RecentConfiguration, current map[string]int64) RecentConfiguration {
	view := RecentConfiguration{ProfileID: entry.ProfileID, AgentFullAccess: entry.AgentFullAccess, RepositoryID: entry.RepositoryID,
		Messenger: entry.Messenger, MessengerScope: entry.MessengerScope, AskQuestions: entry.AskQuestions,
		Participants: []ConfiguredParticipant{}, SucceededAt: entry.SucceededAt}
	for _, p := range entry.Participants {
		view.Participants = append(view.Participants, ConfiguredParticipant{Role: string(p.Role),
			Agent: ConfiguredAgent{Kind: p.Agent.Kind, Model: p.Agent.Model, Effort: p.Agent.Effort, ServiceTier: p.Agent.ServiceTier}})
	}
	if revision, live := current[entry.ProfileID]; live {
		view.Repeat = ConfigurationRepeat{Allowed: true, ProfileRevision: revision}
	} else {
		view.Repeat = ConfigurationRepeat{ReasonCode: RepeatProfileUnavailable}
	}
	return view
}

// SandboxCount tells the create form how many sandboxes exist and how many
// there may be. It is a hint: the create itself decides.
type SandboxCount struct {
	Used    int `json:"used"`
	Maximum int `json:"maximum"`
}
