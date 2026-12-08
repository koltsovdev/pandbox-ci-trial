package session

import (
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Recovery states. Only recovering and required are public; completed is
// kept after a successful recovery so that a workspace stopping again soon
// counts its starts against the same incident.
const (
	RecoveryRecovering = "recovering"
	RecoveryRequired   = "required"
	RecoveryCompleted  = "completed"
)

// Recovery stages, in order.
const (
	recoverySettlePrevious = "settle_previous"
	recoveryInspect        = "inspect_resources"
	recoveryStartServices  = "start_services"
	recoveryStartWorkspace = "start_workspace"
	recoveryVerifyRuntime  = "verify_runtime"
	recoveryPublishContext = "publish_context"
	recoveryOutputGrant    = "verify_output_grant"
	recoveryResources      = "recover_resources"
)

// Reasons why automatic recovery stopped (RecoveryLifecycle.ReasonCode).
const (
	RecoveryContainerMissing        = "container_missing"
	RecoveryServiceContainerMissing = "service_container_missing"
	RecoveryVolumeMissing           = "volume_missing"
	RecoveryVolumeMismatch          = "volume_mismatch"
	RecoveryIdentityMismatch        = "identity_mismatch"
	RecoveryProfileChanged          = "runtime_profile_changed"
	RecoveryRestartedInPlace        = "runtime_restarted_in_place"
	RecoveryStartFailed             = "start_failed"
	RecoveryDeadlineExceeded        = "recovery_deadline_exceeded"
	RecoveryOutputUnconfirmed       = "output_allocation_unconfirmed"
	RecoveryInterrupted             = "recovery_interrupted"
)

const (
	// recoveryWindow bounds one recovery cycle; it is kept across Manager
	// restarts.
	recoveryWindow = 10 * time.Minute
	// recoveryMaxStarts bounds the workspace starts of one incident,
	// including starts that ran and stopped again shortly after success.
	recoveryMaxStarts = 3
	// recoveryIncidentWindow: a workspace that stops again within this time
	// after a successful recovery continues the same incident.
	recoveryIncidentWindow = 10 * time.Minute
	// recoveryServiceWait bounds the wait for one service's readiness; the
	// service is then degraded, as for a ready sandbox, and recovery goes on.
	recoveryServiceWait = 2 * time.Minute
	// recoveryContextWindow bounds the republication of the environment
	// context to the new runtime incarnation.
	recoveryContextWindow = 2 * time.Minute
)

// RecoveryLifecycle is the durable state of the automatic recovery of a
// previously ready sandbox whose workspace container stopped: the same
// container and volumes are started again, never replaced. Its deadline and
// start count survive Manager restarts.
type RecoveryLifecycle struct {
	State   string `bson:"state"`
	Trigger string `bson:"trigger"`
	Stage   string `bson:"stage,omitempty"`
	// Generation is the Manager generation that began this bounded cycle.
	Generation int64     `bson:"generation"`
	StartedAt  time.Time `bson:"started_at"`
	Deadline   time.Time `bson:"deadline"`
	// Starts counts the workspace start intents of this incident.
	Starts int            `bson:"starts"`
	Start  *RecoveryStart `bson:"start,omitempty"`
	// The stop proof of the previous runtime incarnation, kept as history
	// once a new start may have happened. It is not a proof about the
	// current runtime.
	PreviousIncarnation string     `bson:"previous_incarnation,omitempty"`
	PreviousStoppedAt   *time.Time `bson:"previous_stopped_at,omitempty"`
	// Volumes observed before the first start of this recovery.
	Volumes         []appRuntime.RetainedVolume `bson:"volumes,omitempty"`
	ServiceIndex    int                         `bson:"service_index,omitempty"`
	ServiceSince    *time.Time                  `bson:"service_since,omitempty"`
	ContextDeadline *time.Time                  `bson:"context_deadline,omitempty"`
	// ContextRevision is the environment context revision this recovery
	// staged for the new runtime incarnation; 0 until it is staged.
	ContextRevision int64      `bson:"context_revision,omitempty"`
	ReasonCode      string     `bson:"reason_code,omitempty"`
	Message         string     `bson:"message,omitempty"`
	RequiredAt      *time.Time `bson:"required_at,omitempty"`
	// StopPending: recovery stopped after it may have started the workspace;
	// the workspace is stopped again before the stop proof is restored.
	StopPending bool       `bson:"stop_pending,omitempty"`
	CompletedAt *time.Time `bson:"completed_at,omitempty"`
}

// RecoveryStart is one durable workspace start intent. It is saved before
// the start is sent. StartedBefore is Docker's start time of the previous
// run: a different start time proves that this attempt's start happened.
type RecoveryStart struct {
	Attempt       int       `bson:"attempt"`
	IntentAt      time.Time `bson:"intent_at"`
	StartedBefore string    `bson:"started_before,omitempty"`
	// Used: the start happened and the workspace stopped again before the
	// runtime was confirmed; the next start is a new attempt.
	Used bool `bson:"used,omitempty"`
}

func (r RecoveryLifecycle) clone() RecoveryLifecycle {
	if r.Start != nil {
		start := *r.Start
		r.Start = &start
	}
	r.PreviousStoppedAt = cloneTime(r.PreviousStoppedAt)
	r.Volumes = append([]appRuntime.RetainedVolume(nil), r.Volumes...)
	r.ServiceSince = cloneTime(r.ServiceSince)
	r.ContextDeadline = cloneTime(r.ContextDeadline)
	r.RequiredAt = cloneTime(r.RequiredAt)
	r.CompletedAt = cloneTime(r.CompletedAt)
	return r
}

// RecoveryProjection is the public state of an automatic recovery. It is
// present while the sandbox recovers (state recovering) and when automatic
// recovery stopped (state required, with reason_code). The sandbox status
// stays failed meanwhile; ready_for_work is false.
type RecoveryProjection struct {
	State       string     `json:"state"`
	ReasonCode  string     `json:"reason_code,omitempty"`
	Message     string     `json:"message,omitempty"`
	Trigger     string     `json:"trigger"`
	Stage       string     `json:"stage,omitempty"`
	Attempt     int        `json:"attempt"`
	MaxAttempts int        `json:"max_attempts"`
	StartedAt   time.Time  `json:"started_at"`
	Deadline    time.Time  `json:"deadline"`
	NextRetryAt *time.Time `json:"next_retry_at,omitempty"`
	RetryReason string     `json:"retry_reason,omitempty"`
	RequiredAt  *time.Time `json:"required_at,omitempty"`
}

// PublicRecovery shows an ongoing recovery or its required verdict until
// deletion or incompatibility supersedes it.
func (r Record) PublicRecovery() *RecoveryProjection {
	switch r.Status {
	case StateDeleted, StateDeleting, StateIncompatible:
		return nil
	}
	rec := r.Lifecycle.Recovery
	if rec == nil || (rec.State != RecoveryRecovering && rec.State != RecoveryRequired) {
		return nil
	}
	p := &RecoveryProjection{State: rec.State, ReasonCode: rec.ReasonCode, Message: rec.Message, Trigger: rec.Trigger, Stage: rec.Stage,
		Attempt: rec.Starts, MaxAttempts: recoveryMaxStarts, StartedAt: rec.StartedAt, Deadline: rec.Deadline, RequiredAt: cloneTime(rec.RequiredAt)}
	if rec.State == RecoveryRecovering {
		p.NextRetryAt = cloneTime(r.Lifecycle.NextAttemptAt)
		p.RetryReason = r.Lifecycle.Retry.Reason
	}
	return p
}

// RecoveryRequired reports that automatic recovery of this sandbox stopped:
// nothing will start it without another action.
func (r Record) RecoveryRequired() bool {
	return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.State == RecoveryRequired &&
		r.Status == StateFailed && r.Lifecycle.PendingDelete == nil && r.Lifecycle.Delete == nil
}

func (r Record) recovering() bool {
	return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.State == RecoveryRecovering
}

// RecoveryRequiredError is returned by a recovery dependency (the output
// grant) whose state contradicts the live runtime: recovery stops with
// Reason instead of retrying.
type RecoveryRequiredError struct {
	Reason  string
	Message string
}

func (e *RecoveryRequiredError) Error() string { return e.Message }
