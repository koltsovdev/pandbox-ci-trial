package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// Profile is the only form in which an environment profile reaches a
// mobile device. The definition is sent whole: it is the owner's input and
// the body the app sends back on update. Of the API connections only the ids
// of the chosen ones and the revision of that choice are sent. Their address,
// documentation and key are never sent, nor are failure text, images, digests
// and build keys.
type Profile struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Revision    int64                  `json:"revision"`
	Status      string                 `json:"status"`
	CreatedAt   time.Time              `json:"created_at"`
	UpdatedAt   time.Time              `json:"updated_at"`
	Definition  environment.Definition `json:"definition"`
	Candidate   *ProfileCandidate      `json:"candidate,omitempty"`
	Admission   *ProfileAdmission      `json:"admission,omitempty"`
	Preparation *ProfilePreparation    `json:"preparation,omitempty"`
	Ready       *ProfileResolved       `json:"ready,omitempty"`
	Desired     *ProfileResolved       `json:"desired,omitempty"`
	// APIConnectionIDs may name a deleted connection until the next assignment.
	// The revision is the assignment's own, apart from Revision.
	APIConnectionIDs       []string `json:"api_connection_ids"`
	APIConnectionsRevision int64    `json:"api_connections_revision"`
	// ServiceImages is display only: it never decides whether a sandbox can start.
	ServiceImages []ProfileServiceImage `json:"service_images,omitempty"`
}

type ProfileCandidate struct {
	Definition environment.Definition `json:"definition"`
	State      string                 `json:"state"`
	ReasonCode string                 `json:"reason_code,omitempty"`
}

type ProfileAdmission struct {
	State         string     `json:"state"`
	ReasonCode    string     `json:"reason_code,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// ProfilePreparation carries identity because a retry names the
// preparation it expects.
type ProfilePreparation struct {
	Identity         string     `json:"identity"`
	ProfileRevision  int64      `json:"profile_revision"`
	State            string     `json:"state"`
	Stage            string     `json:"stage"`
	StageStartedAt   *time.Time `json:"stage_started_at,omitempty"`
	LastProgressAt   *time.Time `json:"last_progress_at,omitempty"`
	Attempt          int64      `json:"attempt"`
	MaxAttempts      int64      `json:"max_attempts"`
	NextAttemptAt    *time.Time `json:"next_attempt_at,omitempty"`
	RetryAvailableAt *time.Time `json:"retry_available_at,omitempty"`
	ReasonCode       string     `json:"reason_code,omitempty"`
	CanRetry         bool       `json:"can_retry"`
	Percentage       *int       `json:"percentage"`
	// Component is the product name of the one component the state is about.
	Component    string `json:"component,omitempty"`
	SelectorKind string `json:"selector_kind,omitempty"`
	// Source is what a retry_wait waits for, by its product name.
	Source   string     `json:"source,omitempty"`
	FailedAt *time.Time `json:"failed_at,omitempty"`
	// ReasonGroup is absent for a code without one.
	ReasonGroup string `json:"reason_group,omitempty"`
	// TargetBuild is absent when the ready build is the target.
	TargetBuild string `json:"target_build,omitempty"`
	Rebuilding  bool   `json:"rebuilding"`
}

// ProfileResolved is what a release or the desired state actually chose,
// for example under Latest.
type ProfileResolved struct {
	Build      string                   `json:"build,omitempty"`
	Tools      []ProfileResolvedTool    `json:"tools"`
	Services   []ProfileResolvedService `json:"services"`
	Browser    *ProfileResolvedTool     `json:"browser,omitempty"`
	ValidUntil *time.Time               `json:"valid_until,omitempty"`
}

type ProfileResolvedTool struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type ProfileResolvedService struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	MongoMode string `json:"mongo_mode,omitempty"`
}

// FromProfile builds the device's form of a profile that went through
// Profile.PublicAt. An archived profile is not shown to a device; callers
// filter it with Visible.
func FromProfile(profile environment.Profile) Profile {
	view := Profile{ID: profile.ID, Name: profile.Name, Revision: profile.Revision, Status: Code(profile.Status),
		CreatedAt: profile.CreatedAt, UpdatedAt: profile.UpdatedAt, Definition: profile.Definition,
		Ready: resolved(profile.Ready), Desired: resolved(profile.Desired), ServiceImages: serviceImages(profile.ServiceImages),
		APIConnectionIDs: append([]string{}, profile.APIConnectionIDs...), APIConnectionsRevision: profile.APIConnectionsRevision}
	if c := profile.Candidate; c != nil {
		view.Candidate = &ProfileCandidate{Definition: c.Definition, State: Code(c.State)}
		// The candidate's own reason is text; its code is the failed
		// preparation's.
		if c.State == "failed" && profile.Preparation != nil {
			view.Candidate.ReasonCode = Code(profile.Preparation.ReasonCode)
		}
	}
	if a := profile.Admission; a != nil {
		view.Admission = &ProfileAdmission{State: Code(a.State), ReasonCode: Code(a.ReasonCode), NextAttemptAt: a.NextAttemptAt}
	}
	if p := profile.Preparation; p != nil {
		view.Preparation = &ProfilePreparation{Identity: p.Identity, ProfileRevision: p.ProfileRevision, State: Code(p.State),
			Stage: Code(p.Stage), StageStartedAt: p.StageStartedAt, LastProgressAt: p.LastProgressAt, Attempt: p.Attempt,
			MaxAttempts: p.MaxAttempts, NextAttemptAt: p.NextAttemptAt, RetryAvailableAt: p.RetryAvailableAt,
			ReasonCode: Code(p.ReasonCode), CanRetry: p.CanRetry, Percentage: p.Percentage,
			Component: p.Component, SelectorKind: Code(p.SelectorKind), Source: p.Source, FailedAt: p.FailedAt,
			ReasonGroup: preparationReasonGroups[p.ReasonCode],
			TargetBuild: buildNumber(targetFingerprint(profile)), Rebuilding: rebuilding(profile)}
	}
	return view
}

// Visible reports whether a device may see the profile at all.
func Visible(profile environment.Profile) bool {
	return profile.ArchivedAt == nil
}

func resolved(resolution *environment.Resolution) *ProfileResolved {
	if resolution == nil {
		return nil
	}
	view := &ProfileResolved{Build: buildNumber(resolution.EnvironmentFingerprint), Tools: []ProfileResolvedTool{}, Services: []ProfileResolvedService{}}
	for _, tool := range resolution.Tools {
		view.Tools = append(view.Tools, ProfileResolvedTool{ID: tool.ID, Version: tool.Version})
	}
	for _, service := range resolution.Services {
		view.Services = append(view.Services, ProfileResolvedService{ID: service.ID, Version: service.Version, MongoMode: service.MongoMode})
	}
	if browser := resolution.Browser; browser != nil {
		view.Browser = &ProfileResolvedTool{ID: browser.ID, Version: browser.Version}
	}
	if !resolution.ValidUntil.IsZero() {
		until := resolution.ValidUntil
		view.ValidUntil = &until
	}
	return view
}
