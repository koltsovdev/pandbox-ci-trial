package execution

import (
	"context"
	"time"
)

type State string

const (
	StateRetryWaiting State = "retry_waiting"
	StateQueued       State = "queued"
	StateDispatching  State = "dispatching"
	StateRunning      State = "running"
	StateCanceling    State = "canceling"
	StateSucceeded    State = "succeeded"
	StateFailed       State = "failed"
	StateCanceled     State = "canceled"
	StateLost         State = "lost"
)

type AgentAnnotation struct {
	Launcher          string `bson:"launcher,omitempty" json:"launcher,omitempty"`
	SelectionRevision int64  `bson:"selection_revision,omitempty" json:"selection_revision,omitempty"`
	Kind              string `bson:"kind" json:"kind"`
	Model             string `bson:"model" json:"model"`
	Effort            string `bson:"effort" json:"effort"`
	ConversationID    string `bson:"conversation_id,omitempty" json:"conversation_id,omitempty"`
}

type Record struct {
	ClaudeContext   *ClaudeContext   `bson:"claude_context,omitempty" json:"claude_context,omitempty"`
	Provider        *ProviderState   `bson:"provider,omitempty" json:"provider,omitempty"`
	Agent           *AgentAnnotation `bson:"agent,omitempty" json:"agent,omitempty"`
	ID              string           `bson:"_id" json:"id"`
	OwnerID         string           `bson:"owner_id" json:"-"`
	SessionID       string           `bson:"session_id" json:"session_id"`
	IdempotencyKey  string           `bson:"idempotency_key" json:"-"`
	SpecFingerprint string           `bson:"spec_fingerprint,omitempty" json:"-"`
	Argv            []string         `bson:"argv" json:"argv"`
	WorkingDir      string           `bson:"working_dir" json:"working_dir"`
	Environment     []string         `bson:"environment" json:"-"`
	AcceptedAt      *time.Time       `bson:"accepted_at,omitempty" json:"accepted_at,omitempty"`
	DeadlineAt      *time.Time       `bson:"deadline_at,omitempty" json:"deadline_at,omitempty"`
	Observation     *Observation     `bson:"observation,omitempty" json:"observation,omitempty"`
	PolicyRevision  string           `bson:"policy_revision,omitempty" json:"policy_revision,omitempty"`
	// LiveInput keeps the payload's stdin open for Input; PeerKey binds the
	// process generation's pair channel (send_to_peer). Both are internal to
	// V1 pair sessions; the public execution API cannot request them.
	LiveInput bool   `bson:"live_input,omitempty" json:"live_input,omitempty"`
	PeerKey   string `bson:"peer_key,omitempty" json:"-"`

	TimeoutSeconds       int64      `bson:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Status               State      `bson:"status" json:"status"`
	ExpectedIncarnation  string     `bson:"expected_incarnation,omitempty" json:"-"`
	RuntimeIncarnation   string     `bson:"runtime_incarnation,omitempty" json:"runtime_incarnation,omitempty"`
	ProcessProfileID     string     `bson:"process_profile_id,omitempty" json:"process_profile_id,omitempty"`
	ProcessProfileDigest string     `bson:"process_profile_digest,omitempty" json:"process_profile_digest,omitempty"`
	ProcessSpecDigest    string     `bson:"process_spec_digest,omitempty" json:"process_spec_digest,omitempty"`
	SupervisorPID        int        `bson:"supervisor_pid,omitempty" json:"supervisor_pid,omitempty"`
	PayloadPID           int        `bson:"payload_pid,omitempty" json:"payload_pid,omitempty"`
	EarliestCursor       uint64     `bson:"earliest_cursor" json:"earliest_cursor"`
	LatestCursor         uint64     `bson:"latest_cursor" json:"latest_cursor"`
	OutputTruncated      bool       `bson:"output_truncated" json:"output_truncated"`
	OutputComplete       bool       `bson:"output_complete" json:"output_complete"`
	OutputIncomplete     bool       `bson:"output_incomplete,omitempty" json:"output_incomplete,omitempty"`
	OutputUnavailable    bool       `bson:"output_unavailable,omitempty" json:"output_unavailable,omitempty"`
	OutputFailure        string     `bson:"output_failure,omitempty" json:"output_failure,omitempty"`
	OutputPendingBytes   int64      `bson:"output_pending_bytes,omitempty" json:"output_pending_bytes,omitempty"`
	ResourceState        string     `bson:"resource_state,omitempty" json:"resource_state,omitempty"`
	ResourceEndedAt      *time.Time `bson:"resource_ended_at,omitempty" json:"resource_ended_at,omitempty"`
	ExitCode             *int       `bson:"exit_code,omitempty" json:"exit_code,omitempty"`
	ExitSignal           string     `bson:"exit_signal,omitempty" json:"exit_signal,omitempty"`
	Failure              string     `bson:"failure,omitempty" json:"failure,omitempty"`
	Reason               string     `bson:"reason,omitempty" json:"reason,omitempty"`
	StartRejectionCode   string     `bson:"start_rejection_code,omitempty" json:"-"` // the runtime's code of a start it rejected before acceptance (reason start_rejected); Failure is its text
	CreatedAt            time.Time  `bson:"created_at" json:"created_at"`
	DispatchingAt        *time.Time `bson:"dispatching_at,omitempty" json:"dispatching_at,omitempty"`
	StartedAt            *time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	CancelRequestedAt    *time.Time `bson:"cancel_requested_at,omitempty" json:"cancel_requested_at,omitempty"`
	// CancelReason is why V1 asked for the cancellation (empty: before 1331).
	CancelReason CancelReason `bson:"cancel_reason,omitempty" json:"-"`
	FinishedAt   *time.Time   `bson:"finished_at,omitempty" json:"finished_at,omitempty"`
}

// RuntimeCapacityRejected reports an execution the runtime rejected before
// acceptance because its execution or process-owner capacity was full:
// no process ever ran, and the same start may be taken once capacity is
// free. Only the code the runtime gave with a confirmed
// pre-acceptance rejection says so, never the failure text.
func (r Record) RuntimeCapacityRejected() bool {
	return runtimeCapacityRejected(r.Status, r.Reason, r.StartRejectionCode)
}

func runtimeCapacityRejected(status State, reason, code string) bool {
	return status == StateFailed && reason == "start_rejected" && (code == "capacity_exhausted" || code == "resource_capacity_exhausted")
}

func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCanceled, StateLost:
		return true
	default:
		return false
	}
}

type Event struct {
	Sequence uint64 `json:"sequence"`
	Stream   string `json:"stream"`
	Data     string `json:"data"`
	Encoding string `json:"encoding"`
}

type Repository interface {
	InsertExecution(context.Context, Record) (bool, error)
	ExecutionByID(context.Context, string) (Record, error)
	ExecutionByIdempotencyKey(context.Context, string, string) (Record, error)
	UpdateExecution(context.Context, string, State, State, map[string]any) (bool, error)
	ListIncompleteExecutions(context.Context) ([]Record, error)
	ListSessionExecutions(context.Context, string, string, time.Time, string, int) ([]Record, error)
}
