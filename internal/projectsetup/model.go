// Package projectsetup defines automatic repository preparation, independently of image readiness.
package projectsetup

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

const AttemptBudget = 5 * time.Minute

// Spec is an implementation-owned decision, never a user installation setting.
type Spec struct {
	Mode string `bson:"mode" json:"mode"`
}

// CacheOwnerID preserves the stable owner-scoped download-cache identity.
func CacheOwnerID(owner string) string {
	sum := sha256.Sum256([]byte(owner + "\x00npm"))
	return hex.EncodeToString(sum[:])
}

type Inputs struct {
	Action           string `bson:"action" json:"action"`
	Commit           string `bson:"commit" json:"commit"`
	ManifestDigest   string `bson:"manifest_digest" json:"manifest_digest"`
	LockDigest       string `bson:"lock_digest" json:"lock_digest"`
	WorkingDirectory string `bson:"working_directory" json:"working_directory"`
}
type Preparation struct {
	Spec            Spec       `bson:"spec" json:"-"`
	State           string     `bson:"state" json:"state"`
	Phase           string     `bson:"phase,omitempty" json:"phase,omitempty"`
	Generation      int64      `bson:"generation" json:"generation"`
	OperationID     string     `bson:"operation_id,omitempty" json:"operation_id,omitempty"`
	ExecutionID     string     `bson:"execution_id,omitempty" json:"execution_id,omitempty"`
	Fingerprint     string     `bson:"fingerprint,omitempty" json:"fingerprint,omitempty"`
	FinalInputs     *Inputs    `bson:"final_inputs,omitempty" json:"final_inputs,omitempty"`
	Inputs          Inputs     `bson:"inputs" json:"inputs"`
	StartedAt       *time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	Deadline        *time.Time `bson:"deadline,omitempty" json:"deadline,omitempty"`
	FinishedAt      *time.Time `bson:"finished_at,omitempty" json:"finished_at,omitempty"`
	LastConfirmedAt *time.Time `bson:"last_confirmed_at,omitempty" json:"last_confirmed_at,omitempty"`
	ExitCode        *int       `bson:"exit_code,omitempty" json:"exit_code,omitempty"`
	ReasonCode      string     `bson:"reason_code,omitempty" json:"reason_code,omitempty"`
	Message         string     `bson:"message,omitempty" json:"message,omitempty"`
	ContextPayload  []byte     `bson:"context_payload,omitempty" json:"-"`
	// EnvironmentGuide is the text the runtime prepared for the agents'
	// instruction files at the last confirmed context.
	EnvironmentGuide        string `bson:"environment_guide,omitempty" json:"-"`
	ContextRevision         int64  `bson:"context_revision" json:"context_revision"`
	ContextConfirmed        bool   `bson:"context_confirmed" json:"context_confirmed"`
	FeatureAvailable        bool   `bson:"feature_available" json:"feature_available"`
	CacheMaintenancePending bool   `bson:"cache_maintenance_pending,omitempty" json:"-"`
	BrowserPath             string `bson:"browser_path,omitempty" json:"-"`
	// APIRefreshRevision is the context revision staged only to republish edited
	// API connection metadata over a context that was already confirmed.
	APIRefreshRevision int64 `bson:"api_refresh_revision,omitempty" json:"-"`
}

func (p Preparation) Complete() bool {
	return p.State == "not_configured" || p.State == "not_applicable" || p.State == "succeeded"
}

// RefreshingAPIContext reports that only edited API metadata awaits publication
// over a previously confirmed context. Such a refresh is not a preparation
// attempt: it neither consumes the attempt deadline nor withdraws readiness.
// Every other context reset advances ContextRevision and so ends the refresh.
func (p Preparation) RefreshingAPIContext() bool {
	return !p.ContextConfirmed && p.APIRefreshRevision != 0 && p.APIRefreshRevision == p.ContextRevision
}
func (p Preparation) Clone() Preparation {
	if p.FinalInputs != nil {
		value := *p.FinalInputs
		p.FinalInputs = &value
	}
	p.ContextPayload = append([]byte(nil), p.ContextPayload...)
	copyTime := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		v := *t
		return &v
	}
	p.StartedAt = copyTime(p.StartedAt)
	p.Deadline = copyTime(p.Deadline)
	p.FinishedAt = copyTime(p.FinishedAt)
	p.LastConfirmedAt = copyTime(p.LastConfirmedAt)
	if p.ExitCode != nil {
		v := *p.ExitCode
		p.ExitCode = &v
	}
	return p
}
