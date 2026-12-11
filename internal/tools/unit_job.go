package tools

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

const (
	UnitFreeze   = "freezing_inputs"
	UnitBuild    = "installing"
	UnitVerify   = "verifying"
	UnitRetiring = "retiring"
)

// ToolUnitJob is the unit's only durable row. The previous Worker must not be
// able to claim it as an image build after a downgrade. Published keeps its
// exact physical generation during a probe-only refresh of that generation.
type ToolUnitJob struct {
	Key          string                        `bson:"_id"`
	Input        artifact.ToolInputs           `bson:"input"`
	Verification artifact.ToolUnitVerification `bson:"verification"`
	Browser      *environment.BrowserChoice    `bson:"browser,omitempty"`
	BrowserPin   *ComponentRelease             `bson:"browser_pin,omitempty"`
	Source       string                        `bson:"source,omitempty"`
	Frozen       []byte                        `bson:"frozen,omitempty"`
	FrozenDigest string                        `bson:"frozen_digest,omitempty"`
	Status       string                        `bson:"status"`
	Stage        string                        `bson:"stage"`
	Published    *artifact.ToolUnit            `bson:"published,omitempty"`
	Codex        *CodexCapabilityReport        `bson:"codex,omitempty"`
	ProbeProfile string                        `bson:"probe_profile,omitempty"`
	Attempt      *ToolUnitAttempt              `bson:"attempt,omitempty"`
	Generation   int64                         `bson:"generation"`
	Claimant     string                        `bson:"claimant,omitempty"`
	LeaseUntil   *time.Time                    `bson:"lease_until,omitempty"`
	NextAttempt  *time.Time                    `bson:"next_attempt_at,omitempty"`
	Failures     int64                         `bson:"failures,omitempty"`
	LastFailure  *Failure                      `bson:"last_failure,omitempty"`
	CreatedAt    time.Time                     `bson:"created_at"`
	UpdatedAt    time.Time                     `bson:"updated_at"`
	TakeSeq      int64                         `bson:"take_seq,omitempty"`
}

type ToolUnitAttempt struct {
	ID         string `bson:"id"`
	EngineID   string `bson:"engine_id"`
	InstallKey string `bson:"install_key"`
	Volume     string `bson:"volume,omitempty"`
}

type ToolUnitResult struct {
	Unit         artifact.ToolUnit
	Codex        *CodexCapabilityReport
	ProbeProfile string
}

func (j ToolUnitJob) AcquisitionSource() string {
	if j.Attempt != nil || j.Published != nil {
		return ""
	}
	return j.Source
}

type unitRepository interface {
	EnsureToolUnit(context.Context, ToolUnitJob, time.Time) error
	ListToolUnits(context.Context, []string) (map[string]ToolUnitJob, error)
	ToolUnitSourceWait(context.Context, string, time.Time) (*time.Time, error)
	ClaimToolUnit(context.Context, map[string]environment.PreparationOrder, string, string, time.Time, time.Duration) (ToolUnitJob, bool, error)
	ClaimInterruptedToolUnit(context.Context, PreparationSlot, string, time.Time, time.Duration) (ToolUnitJob, bool, error)
	SaveToolUnitInput(context.Context, ToolUnitJob, []byte, string, time.Time) (bool, error)
	SaveToolUnitAttempt(context.Context, ToolUnitJob, ToolUnitAttempt, time.Time) (bool, error)
	CompleteToolUnit(context.Context, ToolUnitJob, ToolUnitResult, time.Time) (bool, error)
	FailToolUnit(context.Context, ToolUnitJob, Failure, bool, time.Time) (bool, error)
	RetryToolUnit(context.Context, ToolUnitJob, time.Time) error
}

func (j ToolUnitJob) ReadyUnit() *artifact.ToolUnit {
	if j.Status != ArtifactReady || j.Stage == UnitRetiring || j.Published == nil || j.Published.Validate() != nil || j.Published.QueueKey != j.Key ||
		j.Published.InstallKey != j.Input.InstalledKey(j.FrozenDigest) ||
		j.Published.Verification != j.Verification.Key(j.Published.InstallKey) {
		return nil
	}
	return j.Published
}
