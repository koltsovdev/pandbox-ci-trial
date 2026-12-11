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

	// Display only, never serialized: the one component this projection
	// reports on, by its product name ("GitHub CLI", or "Codex 0.174.0" for a
	// unit), and whether the wait is its version lookup.
	Component string `json:"-"`
	Lookup    bool   `json:"-"`
}
