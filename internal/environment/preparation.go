package environment

import "time"

// Preparation is a read projection, never an independently persisted lifecycle.
// Status remains the admission summary; State explains current work/waiting.
// ArtifactGeneration and ProgressRevision are source/cycle counters, not a
// lifecycle sequence. ObservedAt timestamps the complete projected snapshot.
type Preparation struct {
	CatalogGenerations    map[string]int64 `json:"-"`
	WorkFence             int64            `json:"-"`
	Identity              string           `json:"identity"`
	ProfileRevision       int64            `json:"profile_revision"`
	DesiredFingerprint    string           `json:"desired_fingerprint,omitempty"`
	State                 string           `json:"state"`
	Stage                 string           `json:"stage"`
	StageStartedAt        *time.Time       `json:"stage_started_at,omitempty"`
	LastProgressAt        *time.Time       `json:"last_progress_at,omitempty"`
	ArtifactGeneration    int64            `json:"artifact_generation"`
	ProgressRevision      int64            `json:"progress_revision"`
	Attempt               int64            `json:"attempt"`
	MaxAttempts           int64            `json:"max_attempts"`
	InfrastructureRetries int64            `json:"infrastructure_retries"`
	NextAttemptAt         *time.Time       `json:"next_attempt_at,omitempty"`
	Source                string           `json:"source,omitempty"`
	Solving               bool             `json:"solving,omitempty"`
	RetryAvailableAt      *time.Time       `json:"retry_available_at,omitempty"`
	ReasonCode            string           `json:"reason_code,omitempty"`
	Reason                string           `json:"reason,omitempty"`
	CanRetry              bool             `json:"can_retry"`
	ObservedAt            time.Time        `json:"observed_at"`
	Percentage            *int             `json:"percentage"`
	// FailedAt is when the reported failure last happened.
	FailedAt *time.Time `json:"failed_at,omitempty"`

	// Component is the one component this projection reports on, by its
	// product name ("GitHub CLI", or "Codex 0.174.0" for a unit). Lookup, not
	// serialized, says whether the wait is its version lookup.
	Component string `json:"component,omitempty"`
	// SelectorKind is how the profile selects that component ("latest" or
	// "exact"), when the projection names one from the definition.
	SelectorKind string `json:"selector_kind,omitempty"`
	Lookup       bool   `json:"-"`
}

// PreparationFailure is the worker's own record of its latest failed attempt
// to prepare a profile's target. Catalogs and units keep their own failures;
// this holds the rest, so the worker backs off and the owner sees why. It
// belongs to one target definition and one Retry: an edit that changes the
// target, a Retry or a successful attempt ends it.
type PreparationFailure struct {
	Definition    string `bson:"definition"`
	RetrySequence int64  `bson:"retry_sequence"`
	Code          string `bson:"code"`
	Stage         string `bson:"stage"`
	// Component is "kind:id" when one component caused the failure.
	Component     string    `bson:"component,omitempty"`
	Message       string    `bson:"message"`
	Attempts      int64     `bson:"attempts"`
	FailedAt      time.Time `bson:"failed_at"`
	NextAttemptAt time.Time `bson:"next_attempt_at"`
}

// PreparationFailureFor returns the record when it belongs to the profile's
// current target and Retry.
func (p Profile) PreparationFailureFor() *PreparationFailure {
	f := p.PreparationFailure
	if f == nil || f.Definition != p.TargetDefinition().PublicationDefinition() || f.RetrySequence != p.RetrySequence {
		return nil
	}
	return f
}
