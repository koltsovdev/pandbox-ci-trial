package conversation

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// LastTurn is the last turn whose end V1 published, with the figures of
// that agent.turn completed event; never the current selection.
type LastTurn struct {
	TurnID          string     `bson:"turn_id,omitempty" json:"turn_id,omitempty"`
	Generation      int        `bson:"generation" json:"generation"`
	Kind            string     `bson:"kind,omitempty" json:"kind,omitempty"`
	Status          string     `bson:"status" json:"status"`
	Selection       Selection  `bson:"selection" json:"selection"`
	StartedAt       *time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	CompletedAt     *time.Time `bson:"completed_at,omitempty" json:"completed_at,omitempty"`
	DurationMS      *int64     `bson:"duration_ms,omitempty" json:"duration_ms,omitempty"`
	Usage           *Usage     `bson:"usage,omitempty" json:"usage,omitempty"`
	UsageIncomplete []string   `bson:"usage_incomplete,omitempty" json:"usage_incomplete,omitempty"`
	OutputGap       bool       `bson:"output_gap,omitempty" json:"output_gap,omitempty"`
	Reason          string     `bson:"reason,omitempty" json:"reason,omitempty"`
	Failure         string     `bson:"failure,omitempty" json:"failure,omitempty"`
}

func (t *LastTurn) clone() *LastTurn {
	if t == nil {
		return nil
	}
	copied := *t
	copied.StartedAt, copied.CompletedAt = cloneTime(t.StartedAt), cloneTime(t.CompletedAt)
	if t.DurationMS != nil {
		duration := *t.DurationMS
		copied.DurationMS = &duration
	}
	if t.Usage != nil {
		usage := t.Usage.clone()
		copied.Usage = &usage
	}
	copied.UsageIncomplete = slices.Clone(t.UsageIncomplete)
	return &copied
}

// ProcessInfo is the participant's current process: when its execution
// started and the CLI version of the sandbox it runs in.
type ProcessInfo struct {
	Generation  int        `json:"generation"`
	ExecutionID string     `json:"execution_id"`
	CLIVersion  string     `json:"cli_version,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
}

// RunningSelection is what the current process runs with, and which of it
// the provider confirmed; the rest is what V1 started it with.
type RunningSelection struct {
	Generation  int    `json:"generation"`
	ExecutionID string `json:"execution_id,omitempty"`
	Selection
	// Confirmed lists the fields the provider reported for this process
	// (model, effort, service_tier); a listed field that is absent was
	// reported as none.
	Confirmed []string `json:"confirmed"`
}

// runsProcess reports a process of the participant that has not ended: an
// execution (none while an admission waits or after a refused create) in a
// running state (a Retiring one whose process ended runs nothing).
// running() alone is a state, not a process.
func (a Participant) runsProcess() bool {
	return a.ExecutionID != "" && a.running() && !a.ProcessEnded
}

// showsProcess excludes the execution owned while dispatch confirmation is
// pending. Older stored participants with no wait can still show a process.
func (a Participant) showsProcess() bool {
	return a.runsProcess() && (a.Wait == nil || a.Wait.Cause != waitUnresolved)
}

// runningSelectionView projects the selection of a live process.
func (a Participant) runningSelectionView() *RunningSelection {
	if !a.showsProcess() || a.Generation == 0 {
		return nil
	}
	view := &RunningSelection{Generation: a.Generation, ExecutionID: a.ExecutionID, Selection: a.selectionForProcess(), Confirmed: []string{}}
	for _, field := range []struct {
		name      string
		confirmed *string
	}{{"model", a.Confirmed.Model}, {"effort", a.Confirmed.Effort}, {"service_tier", a.Confirmed.ServiceTier}} {
		if field.confirmed != nil {
			view.Confirmed = append(view.Confirmed, field.name)
		}
	}
	return view
}

// selectionForProcess applies the same evidence to the live snapshot and
// to a turn that has no selection frozen yet.
func (a *Participant) selectionForProcess() Selection {
	selection := a.runningSelection()
	if a.Spec.Kind == agents.Codex && a.Ending != nil && (a.Ending.Reason == selectionChanged || a.Ending.Action == endStop) {
		// A stop can replace the ending record of a selection change. The
		// requested values may now belong to the next process.
		if a.Confirmed.Model == nil {
			selection.Model = ""
		}
		if a.Confirmed.Effort == nil {
			selection.Effort = ""
		}
	}
	return selection
}
