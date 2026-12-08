package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
)

var (
	ErrNotFound        = errors.New("terminal not found")
	ErrConflict        = errors.New("terminal generation conflict")
	ErrHeadlessSandbox = errors.New("headless sandbox cannot create terminals")
	ErrNotController   = errors.New("attachment does not control terminal input")
)

type openRejectedBeforeAcceptanceError struct {
	cause error
}

func (err *openRejectedBeforeAcceptanceError) Error() string { return err.cause.Error() }
func (err *openRejectedBeforeAcceptanceError) Unwrap() error { return err.cause }

func rejectOpenBeforeAcceptance(cause error) error {
	return &openRejectedBeforeAcceptanceError{cause: cause}
}

// IsOpenRejectedBeforeAcceptance reports that Open stopped before it persisted
// or dispatched the operation. Only this outcome permits a caller to discard
// its idempotency key and deliberately start a different operation.
func IsOpenRejectedBeforeAcceptance(err error) bool {
	var rejected *openRejectedBeforeAcceptanceError
	return errors.As(err, &rejected)
}

type State string

const (
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateEnded    State = "ended"
)

func (s State) Valid() bool {
	switch s {
	case StateStarting, StateRunning, StateStopping, StateEnded:
		return true
	default:
		return false
	}
}

func CanTransition(from, to State) bool {
	switch from {
	case StateStarting:
		return to == StateRunning || to == StateStopping || to == StateEnded
	case StateRunning:
		return to == StateStopping || to == StateEnded
	case StateStopping:
		return to == StateEnded
	default:
		return false
	}
}

type EndReason string

const (
	EndShellExited            EndReason = "shell_exited"
	EndStartFailed            EndReason = "start_failed"
	EndOutputLimitExceeded    EndReason = "output_limit_exceeded"
	EndUserTerminated         EndReason = "user_terminated"
	EndRuntimeLost            EndReason = "runtime_lost"
	EndContainerStopped       EndReason = "container_stopped"
	EndContainerRestarted     EndReason = "container_restarted"
	EndTerminationUnconfirmed EndReason = "termination_unconfirmed"
	EndUnknown                EndReason = "unknown"
	EndRuntimeIncompatible    EndReason = "runtime_incompatible"
)

func (r EndReason) Valid() bool {
	switch r {
	case EndShellExited, EndStartFailed, EndOutputLimitExceeded, EndUserTerminated, EndRuntimeLost, EndContainerStopped,
		EndContainerRestarted, EndTerminationUnconfirmed, EndUnknown, EndRuntimeIncompatible:
		return true
	default:
		return false
	}
}

// DisplayState is independent from process State. A running terminal may be
// temporarily paused for a newly attaching viewer while the authoritative PTY
// and xterm continue consuming output.
type DisplayState string

const (
	DisplayLive      DisplayState = "live"
	DisplayRestoring DisplayState = "restoring"
	DisplayPaused    DisplayState = "paused"
)

func (s DisplayState) Valid() bool {
	switch s {
	case DisplayLive, DisplayRestoring, DisplayPaused:
		return true
	default:
		return false
	}
}

type AgentMetadata struct {
	TranscriptPath    string     `bson:"transcript_path,omitempty" json:"transcript_path,omitempty"`
	AuthError         string     `bson:"auth_error,omitempty" json:"auth_error,omitempty"`
	Kind              string     `bson:"kind" json:"kind"`
	Activity          string     `bson:"activity" json:"activity"`
	Model             string     `bson:"model,omitempty" json:"model,omitempty"`
	Effort            string     `bson:"effort,omitempty" json:"effort,omitempty"`
	Repository        string     `bson:"repository,omitempty" json:"repository,omitempty"`
	Binding           string     `bson:"binding,omitempty" json:"binding,omitempty"`
	BindingState      string     `bson:"binding_state,omitempty" json:"binding_state,omitempty"`
	ObserverState     string     `bson:"observer_state,omitempty" json:"observer_state,omitempty"`
	ModelState        string     `bson:"model_state,omitempty" json:"model_state,omitempty"`
	EffortState       string     `bson:"effort_state,omitempty" json:"effort_state,omitempty"`
	RepositoryState   string     `bson:"repository_state,omitempty" json:"repository_state,omitempty"`
	Revision          int64      `bson:"revision" json:"revision"`
	PendingInputCount int        `bson:"pending_input_count" json:"pending_input_count"`
	StatusReason      string     `bson:"status_reason,omitempty" json:"status_reason,omitempty"`
	StatusReasonCode  string     `bson:"status_reason_code,omitempty" json:"status_reason_code,omitempty"`
	ObservedAt        *time.Time `bson:"observed_at,omitempty" json:"observed_at,omitempty"`
}

func (metadata AgentMetadata) ConfirmedBinding() bool {
	return metadata.ObservedAt != nil && metadata.Binding != "" && metadata.BindingState == "bound" &&
		metadata.ObserverState == "available" && metadata.AuthError == ""
}

// MarshalJSON keeps the runtime-only root thread identity out of public API
// responses while allowing the same type to decode authenticated runtime data.
func (metadata AgentMetadata) MarshalJSON() ([]byte, error) {
	type publicAgentMetadata struct {
		Kind              string     `json:"kind"`
		Activity          string     `json:"activity"`
		Model             string     `json:"model,omitempty"`
		Effort            string     `json:"effort,omitempty"`
		Repository        string     `json:"repository,omitempty"`
		BindingState      string     `json:"binding_state,omitempty"`
		ObserverState     string     `json:"observer_state,omitempty"`
		ModelState        string     `json:"model_state,omitempty"`
		EffortState       string     `json:"effort_state,omitempty"`
		RepositoryState   string     `json:"repository_state,omitempty"`
		Revision          int64      `json:"revision"`
		PendingInputCount int        `json:"pending_input_count"`
		StatusReason      string     `json:"status_reason,omitempty"`
		StatusReasonCode  string     `json:"status_reason_code,omitempty"`
		ObservedAt        *time.Time `json:"observed_at,omitempty"`
	}
	return json.Marshal(publicAgentMetadata{
		Kind: metadata.Kind, Activity: metadata.Activity, Model: metadata.Model, Effort: metadata.Effort,
		Repository: metadata.Repository, BindingState: metadata.BindingState, ObserverState: metadata.ObserverState,
		ModelState: metadata.ModelState, EffortState: metadata.EffortState, RepositoryState: metadata.RepositoryState,
		Revision: metadata.Revision, PendingInputCount: metadata.PendingInputCount,
		StatusReason: metadata.StatusReason, StatusReasonCode: metadata.StatusReasonCode, ObservedAt: metadata.ObservedAt,
	})
}

type Record struct {
	CleanupStatus        string         `bson:"cleanup_status,omitempty" json:"cleanup_status,omitempty"`
	CleanupReason        string         `bson:"cleanup_reason,omitempty" json:"cleanup_reason,omitempty"`
	ForceCloseRequested  bool           `bson:"force_close_requested,omitempty" json:"force_close_requested,omitempty"`
	RecapRevision        int64          `bson:"recap_revision,omitempty" json:"recap_revision"`
	Recap                *recap.Record  `bson:"recap,omitempty" json:"recap,omitempty"`
	RecapEnabled         *bool          `bson:"recap_enabled,omitempty" json:"recap_enabled,omitempty"`
	RecapSettingRevision int64          `bson:"recap_setting_revision,omitempty" json:"recap_setting_revision,omitempty"`
	ID                   string         `bson:"_id" json:"id"`
	OwnerID              string         `bson:"owner_id" json:"-"`
	SessionID            string         `bson:"session_id" json:"session_id"`
	Purpose              string         `bson:"purpose,omitempty" json:"purpose,omitempty"`
	TargetGeneration     string         `bson:"target_generation,omitempty" json:"target_generation,omitempty"`
	Generation           int64          `bson:"generation" json:"generation"`
	OperationID          string         `bson:"operation_id" json:"operation_id"`
	CloseOperationID     string         `bson:"close_operation_id,omitempty" json:"close_operation_id,omitempty"`
	RequestFingerprint   string         `bson:"request_fingerprint,omitempty" json:"-"`
	OpenOutcome          string         `bson:"open_outcome,omitempty" json:"-"`
	OpenErrorCode        string         `bson:"open_error_code,omitempty" json:"-"`
	OpenErrorMessage     string         `bson:"open_error_message,omitempty" json:"-"`
	StartFailureStage    string         `bson:"start_failure_stage,omitempty" json:"start_failure_stage,omitempty"`
	OpenErrorReason      string         `bson:"open_error_reason,omitempty" json:"-"`
	Title                string         `bson:"title,omitempty" json:"title"`
	TitleRevision        int64          `bson:"title_revision,omitempty" json:"title_revision"`
	TitleUpdatedAt       *time.Time     `bson:"title_updated_at,omitempty" json:"title_updated_at,omitempty"`
	LaunchKind           string         `bson:"launch_kind,omitempty" json:"launch_kind,omitempty"`
	Agent                *AgentMetadata `bson:"agent,omitempty" json:"agent,omitempty"`
	Argv                 []string       `bson:"argv,omitempty" json:"argv"`
	WorkingDir           string         `bson:"working_dir,omitempty" json:"working_dir"`
	Environment          []string       `bson:"environment" json:"environment"`
	Columns              uint           `bson:"columns" json:"columns"`
	Rows                 uint           `bson:"rows" json:"rows"`
	RuntimeIncarnation   string         `bson:"runtime_incarnation,omitempty" json:"runtime_incarnation,omitempty"`
	ProcessProfileID     string         `bson:"process_profile_id,omitempty" json:"process_profile_id,omitempty"`
	ProcessProfileDigest string         `bson:"process_profile_digest,omitempty" json:"process_profile_digest,omitempty"`
	ProcessSpecDigest    string         `bson:"process_spec_digest,omitempty" json:"process_spec_digest,omitempty"`
	SupervisorPID        int            `bson:"supervisor_pid,omitempty" json:"supervisor_pid,omitempty"`
	PayloadPID           int            `bson:"payload_pid,omitempty" json:"payload_pid,omitempty"`
	State                State          `bson:"state" json:"state"`
	ControllerID         string         `bson:"controller_id,omitempty" json:"controller_id,omitempty"`
	ControllerEpoch      int64          `bson:"controller_epoch" json:"controller_epoch"`
	EarliestCursor       uint64         `bson:"earliest_cursor" json:"earliest_cursor"`
	LatestCursor         uint64         `bson:"latest_cursor" json:"latest_cursor"`
	OutputTruncated      bool           `bson:"output_truncated" json:"output_truncated"`
	DisplayState         DisplayState   `bson:"display_state,omitempty" json:"display_state,omitempty"`
	DisplayReason        string         `bson:"display_reason,omitempty" json:"display_reason,omitempty"`
	DisplayCursor        uint64         `bson:"display_cursor,omitempty" json:"display_cursor,omitempty"`
	ExitCode             *int           `bson:"exit_code,omitempty" json:"exit_code,omitempty"`
	EndReason            EndReason      `bson:"end_reason,omitempty" json:"end_reason,omitempty"`
	CreatedAt            time.Time      `bson:"created_at" json:"created_at"`
	StartedAt            *time.Time     `bson:"started_at,omitempty" json:"started_at,omitempty"`
	FirstAgentBoundAt    *time.Time     `bson:"first_agent_bound_at,omitempty" json:"-"`
	InitialModelRecorded bool           `bson:"initial_model_recorded,omitempty" json:"-"`
	StopRequestedAt      *time.Time     `bson:"stop_requested_at,omitempty" json:"stop_requested_at,omitempty"`
	EndedAt              *time.Time     `bson:"ended_at,omitempty" json:"ended_at,omitempty"`
	ClosedAt             *time.Time     `bson:"closed_at,omitempty" json:"closed_at,omitempty"`
	DetectedAt           *time.Time     `bson:"detected_at,omitempty" json:"detected_at,omitempty"`
}

const (
	PurposeWorkspace  = "workspace"
	PurposeCodexLogin = "codex_login"

	// OpenOutcomeRejectedBeforeAcceptance is a durable negative receipt. It
	// occupies the same (session_id, operation_id) uniqueness boundary as an
	// accepted terminal, but is never exposed as terminal history.
	OpenOutcomeRejectedBeforeAcceptance = "rejected_before_acceptance"
)

func (r Record) RejectedBeforeAcceptance() bool {
	return r.OpenOutcome == OpenOutcomeRejectedBeforeAcceptance
}

func (r Record) EffectivePurpose() string {
	if r.Purpose == "" {
		return PurposeWorkspace
	}
	return r.Purpose
}

type Attachment struct {
	ID              string `json:"id"`
	PrincipalID     string `json:"principal_id"`
	AccessSessionID string `json:"access_session_id"`
	ClientID        string `json:"client_id"`
	TerminalID      string `json:"terminal_id"`
	Generation      int64  `json:"generation"`
	Controller      bool   `json:"controller"`
	ControllerEpoch int64  `json:"controller_epoch"`
}

type ControlState string

const (
	ControlFree         ControlState = "free"
	ControlAcquiring    ControlState = "acquiring"
	ControlHeld         ControlState = "held"
	ControlReconnecting ControlState = "reconnecting"
)

type ControlPending struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

// ControlView is an attachment-specific projection. It is never persisted in
// MongoDB because only the runtime Tab owner can grant terminal authority.
type ControlView struct {
	State                ControlState    `json:"state"`
	OwnerRelation        string          `json:"owner_relation"`
	ControlRevision      int64           `json:"control_revision"`
	ControllerEpoch      int64           `json:"controller_epoch"`
	Pending              *ControlPending `json:"pending,omitempty"`
	ReconnectExpiresInMS int64           `json:"reconnect_expires_in_ms,omitempty"`
	Grant                bool            `json:"grant"`
}

type Repository interface {
	InsertTerminal(context.Context, Record) (bool, error)
	TerminalByID(context.Context, string) (Record, error)
	TerminalByOperation(context.Context, string, string) (Record, error)
	ListTerminals(context.Context, string) ([]Record, error)
	TransitionTerminal(context.Context, string, State, State, map[string]any) (bool, error)
	UpdateTerminal(context.Context, string, State, map[string]any) (bool, error)
	RenameTerminal(context.Context, Record, string, time.Time) (Record, bool, error)
	UpdateTerminalAgent(context.Context, string, State, int64, string, AgentMetadata) (bool, error)
	ListIncompleteTerminals(context.Context) ([]Record, error)
}

// PageRepository keeps growing terminal history bounded at the persistence
// boundary. Cursor identifies the last item of the previous stable
// (created_at, id) page.
type PageRepository interface {
	ListTerminalsPage(context.Context, string, string, string, int, bool) ([]Record, string, error)
}
