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

// Reasons a configuration cannot be repeated from a device, in the order
// they are given when more than one applies: a property of the
// configuration itself before the state of the profile. The set may grow.
const (
	// RepeatMessenger: the configuration chose the messenger, an option a
	// device cannot set (mobile_option_forbidden).
	RepeatMessenger = "messenger_option_forbidden"
	// RepeatProfileUnavailable: the profile is archived or no longer
	// exists.
	RepeatProfileUnavailable = "profile_unavailable"
)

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

// NeedsProfiles reports whether any configuration's answer depends on the
// owner's profiles: none does when there are none or each chose the
// messenger.
func NeedsProfiles(entries []conversation.RecentConfiguration) bool {
	for _, entry := range entries {
		if !messengerChosen(entry) {
			return true
		}
	}
	return false
}

func messengerChosen(entry conversation.RecentConfiguration) bool {
	return entry.Messenger || entry.MessengerScope != ""
}

func fromRecentConfiguration(entry conversation.RecentConfiguration, current map[string]int64) RecentConfiguration {
	view := RecentConfiguration{ProfileID: entry.ProfileID, AgentFullAccess: entry.AgentFullAccess, RepositoryID: entry.RepositoryID,
		Participants: []ConfiguredParticipant{}, SucceededAt: entry.SucceededAt}
	for _, p := range entry.Participants {
		view.Participants = append(view.Participants, ConfiguredParticipant{Role: string(p.Role),
			Agent: ConfiguredAgent{Kind: p.Agent.Kind, Model: p.Agent.Model, Effort: p.Agent.Effort, ServiceTier: p.Agent.ServiceTier}})
	}
	revision, live := current[entry.ProfileID]
	switch {
	case messengerChosen(entry):
		// Leaving the messenger out would start another configuration than
		// the one shown.
		view.Repeat = ConfigurationRepeat{ReasonCode: RepeatMessenger}
	case !live:
		view.Repeat = ConfigurationRepeat{ReasonCode: RepeatProfileUnavailable}
	default:
		view.Repeat = ConfigurationRepeat{Allowed: true, ProfileRevision: revision}
	}
	return view
}
