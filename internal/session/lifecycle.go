package session

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const LifecycleSchemaVersion = 1

type LifecycleStep string

const (
	StepResolveSpec            LifecycleStep = "resolve_spec"
	StepEnsureDownloadCache    LifecycleStep = "ensure_download_cache"
	StepEnsureWorkspace        LifecycleStep = "ensure_workspace"
	StepEnsureServiceNetwork   LifecycleStep = "ensure_service_network"
	StepEnsureServiceImage     LifecycleStep = "ensure_service_image"
	StepEnsureServiceVolume    LifecycleStep = "ensure_service_volume"
	StepEnsureServiceContainer LifecycleStep = "ensure_service_container"
	StepObserveService         LifecycleStep = "observe_service"
	StepWorkspaceRecorded      LifecycleStep = "workspace_recorded"
	StepInitialStart           LifecycleStep = "initial_start"
	StepVerifyRuntime          LifecycleStep = "verify_runtime"
	StepMaterializeWorkspace   LifecycleStep = "materialize_workspace"
	StepPrepareRepository      LifecycleStep = "prepare_repository"
	StepVerifyPreparation      LifecycleStep = "verify_preparation"
	StepComplete               LifecycleStep = "complete"
	StepObserveReady           LifecycleStep = "observe_ready"
	StepFailed                 LifecycleStep = "failed"
	StepDeleteAccept           LifecycleStep = "delete_accept"
	StepCloseAdmission         LifecycleStep = "close_admission"
	StepInspectClose           LifecycleStep = "inspect_close"
	StepReopenAdmission        LifecycleStep = "reopen_after_rejection"
	StepDeleteResources        LifecycleStep = "delete_resources"
	StepConfirmDeleted         LifecycleStep = "confirm_deleted"
	StepStopWorkspace          LifecycleStep = "stop_workspace"
	StepStopServices           LifecycleStep = "stop_services"
	StepRecoverStopped         LifecycleStep = "recover_stopped"
)

func (s LifecycleStep) Valid() bool {
	switch s {
	case StepResolveSpec, StepEnsureDownloadCache, StepEnsureWorkspace, StepEnsureServiceNetwork, StepEnsureServiceImage,
		StepEnsureServiceVolume, StepEnsureServiceContainer, StepObserveService, StepWorkspaceRecorded,
		StepInitialStart, StepVerifyRuntime,
		StepMaterializeWorkspace, StepPrepareRepository, StepVerifyPreparation,
		StepComplete, StepObserveReady, StepFailed, StepDeleteAccept,
		StepCloseAdmission, StepInspectClose, StepReopenAdmission,
		StepDeleteResources, StepConfirmDeleted, StepStopWorkspace, StepStopServices, StepRecoverStopped:
		return true
	default:
		return false
	}
}

type RetryState struct {
	Step        LifecycleStep `bson:"step,omitempty" json:"-"`
	Attempts    int           `bson:"attempts,omitempty" json:"-"`
	Reason      string        `bson:"reason,omitempty" json:"-"`
	LastErrorAt *time.Time    `bson:"last_error_at,omitempty" json:"-"`
}

type PreparationPlan struct {
	Version             int    `bson:"version" json:"-"`
	RepositoryID        string `bson:"repository_id,omitempty" json:"-"`
	RepositoryPath      string `bson:"repository_path,omitempty" json:"-"`
	CloneURL            string `bson:"clone_url,omitempty" json:"-"`
	DefaultBranch       string `bson:"default_branch,omitempty" json:"-"`
	CredentialProvider  string `bson:"credential_provider,omitempty" json:"-"`
	CredentialName      string `bson:"credential_name,omitempty" json:"-"`
	OperationID         string `bson:"operation_id,omitempty" json:"-"`
	ExecutionID         string `bson:"execution_id,omitempty" json:"-"`
	SpecFingerprint     string `bson:"spec_fingerprint,omitempty" json:"-"`
	TargetIncarnation   string `bson:"target_incarnation,omitempty" json:"-"`
	TargetProfileID     string `bson:"target_profile_id,omitempty" json:"-"`
	TargetProfileDigest string `bson:"target_profile_digest,omitempty" json:"-"`
	ResultConfirmed     bool   `bson:"result_confirmed,omitempty" json:"-"`
	Commit              string `bson:"commit,omitempty" json:"-"`
	// GitAccess is what workspace materialization actually granted. The
	// environment guide states only this access.
	GitAccess []GitAccess `bson:"git_access,omitempty" json:"-"`
	// GitIdentity is the author workspace materialization wrote into the
	// sandbox's global Git configuration. Older records lack it.
	GitIdentity *GitIdentity `bson:"git_identity,omitempty" json:"-"`
	// RepositoryWebURL is the repository's page on its source, derived from
	// the resolved clone URL; nothing but its host and path is kept.
	RepositoryWebURL string `bson:"repository_web_url,omitempty" json:"-"`
}

// GitIdentity is the commit author and committer of a sandbox.
type GitIdentity struct {
	Name  string `bson:"name" json:"-"`
	Email string `bson:"email" json:"-"`
}

// MaterializedWorkspace is what workspace materialization granted and wrote.
type MaterializedWorkspace struct {
	GitAccess   []GitAccess
	GitIdentity *GitIdentity
}

// GitAccess is one Git source whose credential was materialized in the
// sandbox: its configured host and the source CLI that was authenticated
// with it ("" when that CLI is not installed).
type GitAccess struct {
	Source string `bson:"source" json:"-"`
	Host   string `bson:"host" json:"-"`
	CLI    string `bson:"cli,omitempty" json:"-"`
}

type FrozenProvisionSpec struct {
	DownloadCacheOwner string                  `bson:"download_cache_owner,omitempty" json:"-"`
	Version            int                     `bson:"version" json:"-"`
	Environment        *environment.Resolution `bson:"environment,omitempty" json:"-"`
	BaseImage          string                  `bson:"base_image" json:"-"`
	NetworkName        string                  `bson:"network_name,omitempty" json:"-"`
	Tools              []Tool                  `bson:"tools" json:"-"`
	NestedSandbox      bool                    `bson:"nested_sandbox" json:"-"`
	AgentEnvironment   []string                `bson:"agent_environment" json:"-"`
	SecurityProfile    string                  `bson:"security_profile" json:"-"`
	Fingerprint        string                  `bson:"fingerprint" json:"-"`
	Preparation        PreparationPlan         `bson:"preparation" json:"-"`
	ServiceSteps       []FrozenServiceStep     `bson:"service_steps,omitempty" json:"-"`
}

type FrozenServiceStep struct {
	ID                string    `bson:"id" json:"-"`
	ContainerID       string    `bson:"container_id,omitempty" json:"-"`
	ImageMaterialized bool      `bson:"image_materialized,omitempty" json:"-"`
	VolumeConfirmed   bool      `bson:"volume_confirmed,omitempty" json:"-"`
	Ready             bool      `bson:"ready,omitempty" json:"-"`
	Health            string    `bson:"health,omitempty" json:"-"`
	HealthFailures    int       `bson:"health_failures,omitempty" json:"-"`
	ObservedAt        time.Time `bson:"observed_at,omitempty" json:"-"`
	// StartFailure says why the service did not start with its sandbox, or at
	// its last retry. Ready stays false: the service was never ready here.
	StartFailure *ServiceStartFailure `bson:"start_failure,omitempty" json:"-"`
	// StartRetryAt is when an explicit retry of a service that never started
	// first observed its fresh container. Like StepStartedAt of
	// observe_service at provisioning, it starts that retry's readiness bound
	// after the image, volume and container are in place.
	StartRetryAt *time.Time `bson:"start_retry_at,omitempty" json:"-"`
	// StartedAt is when the service first became ready in this sandbox, at
	// its start or at a retry. The profile's last-start mark reads it.
	StartedAt *time.Time `bson:"started_at,omitempty" json:"-"`
}

// Stages of a service start that failed.
const (
	// No start was attempted: the image could not be obtained, or the
	// sandbox's time for service starts ran out first.
	ServiceNotStarted = "not_started"
	// The process exited during startup.
	ServiceExited = "exited"
	// It ran but did not become ready within its bound.
	ServiceNotReady = "not_ready"
)

// ServiceStartFailure is the launch observation of one service of one
// sandbox. Message is bounded and redacted; ExitCode is the container's.
type ServiceStartFailure struct {
	Stage      string    `bson:"stage"`
	ReasonCode string    `bson:"reason_code"`
	ExitCode   *int      `bson:"exit_code,omitempty"`
	Message    string    `bson:"message"`
	At         time.Time `bson:"at"`
}

type ProvisionLifecycle struct {
	OperationID             string                       `bson:"operation_id" json:"-"`
	StartedAt               time.Time                    `bson:"started_at" json:"-"`
	Deadline                time.Time                    `bson:"deadline" json:"-"`
	StepStartedAt           time.Time                    `bson:"step_started_at" json:"-"`
	LastProgressAt          time.Time                    `bson:"last_progress_at" json:"-"`
	DispatchAttempts        int                          `bson:"dispatch_attempts" json:"-"`
	UncertainStep           LifecycleStep                `bson:"uncertain_step,omitempty" json:"-"`
	NoDispatchProof         *ProvisioningNoDispatchProof `bson:"no_dispatch_proof,omitempty" json:"-"`
	FailedStep              LifecycleStep                `bson:"failed_step,omitempty" json:"-"`
	ResourcesMayExist       bool                         `bson:"resources_may_exist,omitempty" json:"-"`
	CleanupBlockedReason    string                       `bson:"cleanup_blocked_reason,omitempty" json:"-"`
	Step                    LifecycleStep                `bson:"step" json:"-"`
	Spec                    FrozenProvisionSpec          `bson:"spec" json:"-"`
	WorkspaceName           string                       `bson:"workspace_name,omitempty" json:"-"`
	WorkspaceCreated        bool                         `bson:"workspace_created,omitempty" json:"-"`
	ServiceNetworkConfirmed bool                         `bson:"service_network_confirmed,omitempty" json:"-"`
	InitialStartSent        bool                         `bson:"initial_start_sent,omitempty" json:"-"`
	InitialStartDone        bool                         `bson:"initial_start_done,omitempty" json:"-"`
}

// ProvisioningNoDispatchProof is exact evidence from the live executor that a
// persisted write-ahead marker never reached its provider call.
type ProvisioningNoDispatchProof struct {
	OperationID     string        `bson:"operation_id" json:"-"`
	Step            LifecycleStep `bson:"step" json:"-"`
	Attempt         int           `bson:"attempt" json:"-"`
	OwnerGeneration int64         `bson:"owner_generation" json:"-"`
	ProvenAt        time.Time     `bson:"proven_at" json:"-"`
}

type DeleteIntent struct {
	CheckID     string    `bson:"check_id,omitempty" json:"-"`
	OperationID string    `bson:"operation_id" json:"operation_id"`
	Force       bool      `bson:"force" json:"force"`
	RequestedAt time.Time `bson:"requested_at" json:"requested_at"`
}

type DeleteLifecycle struct {
	CheckID             string        `bson:"check_id,omitempty" json:"-"`
	RequestedAt         time.Time     `bson:"requested_at,omitempty" json:"-"`
	OperationID         string        `bson:"operation_id" json:"operation_id"`
	Force               bool          `bson:"force" json:"force"`
	Step                LifecycleStep `bson:"step" json:"phase"`
	AdmissionRevision   int64         `bson:"admission_revision,omitempty" json:"-"`
	Report              CloseReport   `bson:"report,omitempty" json:"-"`
	ReportTruncated     bool          `bson:"report_truncated,omitempty" json:"-"`
	ServiceCleanupPhase string        `bson:"service_cleanup_phase,omitempty" json:"-"`
	ServiceCleanupIndex int           `bson:"service_cleanup_index,omitempty" json:"-"`
}

func (l Lifecycle) DeletionError() string {
	if l.Delete != nil {
		if result := l.LastDeleteResult; result != nil && result.Outcome == "failed" {
			return result.Reason
		}
		if l.Retry.Step == l.Delete.Step {
			return l.Retry.Reason
		}
	}
	return ""
}

type DeleteResult struct {
	OperationID     string       `bson:"operation_id" json:"operation_id"`
	Outcome         string       `bson:"outcome" json:"outcome"`
	Reason          string       `bson:"reason,omitempty" json:"reason,omitempty"`
	Report          *CloseReport `bson:"report,omitempty" json:"close_check,omitempty"`
	ReportTruncated bool         `bson:"report_truncated,omitempty" json:"report_truncated,omitempty"`
	CompletedAt     time.Time    `bson:"completed_at" json:"completed_at"`
}

type IncompatibilityLifecycle struct {
	Runtime            appRuntime.RuntimeIncompatibility `bson:"runtime" json:"runtime"`
	DetectedAt         time.Time                         `bson:"detected_at" json:"detected_at"`
	Step               LifecycleStep                     `bson:"step" json:"-"`
	WorkspaceStoppedAt *time.Time                        `bson:"workspace_stopped_at,omitempty" json:"-"`
	StoppedAt          *time.Time                        `bson:"stopped_at,omitempty" json:"stopped_at,omitempty"`
	ServiceIndex       int                               `bson:"service_index" json:"-"`
}
type IncompatibilityProjection struct {
	ReasonCode    string                            `json:"reason_code"`
	Runtime       appRuntime.RuntimeIncompatibility `json:"observed_runtime"`
	DetectedAt    time.Time                         `json:"detected_at"`
	StoppedAt     *time.Time                        `json:"stopped_at,omitempty"`
	Stage         string                            `json:"stage"`
	Phase         LifecycleStep                     `json:"phase"`
	BlockedReason string                            `json:"blocked_reason,omitempty"`
	NextRetryAt   *time.Time                        `json:"next_retry_at,omitempty"`
	Attempt       int                               `json:"attempt"`
	Revision      int64                             `json:"revision"`
}

func (r Record) PublicIncompatibility() *IncompatibilityProjection {
	l := r.Lifecycle
	in := l.Incompatibility
	if in == nil {
		return nil
	}
	stage := "stopping"
	if in.StoppedAt != nil {
		stage = "stopped"
	} else if l.Retry.Attempts >= 3 || (l.Retry.Attempts > 0 && (l.Retry.Reason == "identity_conflict" || l.Retry.Reason == "permission_denied" || l.Retry.Reason == "invalid_runtime_spec")) {
		stage = "blocked"
	}
	return &IncompatibilityProjection{ReasonCode: in.Runtime.ReasonCode, Runtime: in.Runtime, DetectedAt: in.DetectedAt, StoppedAt: cloneTime(in.StoppedAt), Stage: stage, Phase: in.Step, BlockedReason: l.Retry.Reason, NextRetryAt: cloneTime(l.NextAttemptAt), Attempt: l.Retry.Attempts, Revision: l.Revision}
}

// PendingWorkspaceCleanup is not stop proof. Startup child recovery must let
// the lifecycle worker observe this owned failed container before automatic
// cleanup or retention, rather than treating unreachable as process exit.
func (r Record) PendingWorkspaceCleanup() bool {
	return r.Status == StateFailed && r.ContainerID != "" && r.CleanupPending && r.Lifecycle.RuntimeStoppedAt == nil &&
		(!r.RuntimeReachable || r.failedProvisioningCleanup())
}

func (r Record) failedProvisioningCleanup() bool {
	return r.Status == StateFailed && r.FirstReadyAt == nil && r.CleanupPending && r.Lifecycle.PendingDelete == nil &&
		(r.Lifecycle.Delete == nil || r.Lifecycle.Delete.OperationID == r.Lifecycle.Provision.OperationID)
}

// failedProvisioningSettled matches the terminal state written by cleanupFailed.
// A late wakeup must not inspect the removed container and replace the failure.
func (r Record) failedProvisioningSettled() bool {
	l := r.Lifecycle
	return r.Status == StateFailed && r.FirstReadyAt == nil && !r.CleanupPending &&
		l.Provision.Step == StepFailed && l.RuntimeStoppedAt != nil && l.NextAttemptAt == nil &&
		l.PendingDelete == nil && l.Delete == nil && l.Recovery == nil
}

// Stop proof is deliberately independent of guest reachability. Child recovery
// may release execution ownership only after this durable Docker observation.
func (r Record) RetainedWorkspaceStopped() bool {
	return r.Status == StateIncompatible && r.Lifecycle.Incompatibility != nil && r.Lifecycle.Incompatibility.WorkspaceStoppedAt != nil
}

// ProcessesStopped is positive proof that no process of the sandbox runs
// any more: its container is confirmed stopped or deleted. A failed or
// unreachable runtime alone, or a new runtime incarnation in the same
// container, is not.
func (r Record) ProcessesStopped() bool {
	return r.RetainedWorkspaceStopped() || r.Status == StateDeleted || (r.Status == StateFailed && r.Lifecycle.RuntimeStoppedAt != nil)
}

type Lifecycle struct {
	ProjectPreparation *projectsetup.Preparation `bson:"project_preparation,omitempty" json:"-"`
	Incompatibility    *IncompatibilityLifecycle `bson:"incompatibility,omitempty" json:"-"`
	// Positive stop/absence proof from ordinary runtime-loss reconciliation.
	// Failed/unreachable alone must not discharge child process ownership.
	RuntimeStoppedAt *time.Time `bson:"runtime_stopped_at,omitempty" json:"-"`
	// Recovery of a previously ready workspace whose container stopped.
	Recovery *RecoveryLifecycle `bson:"recovery,omitempty" json:"-"`

	SchemaVersion                int                `bson:"schema_version" json:"-"`
	Revision                     int64              `bson:"revision" json:"-"`
	OwnerGeneration              int64              `bson:"owner_generation" json:"-"`
	ResourcesRecoveredGeneration int64              `bson:"resources_recovered_generation,omitempty" json:"-"`
	NextAttemptAt                *time.Time         `bson:"next_attempt_at,omitempty" json:"-"`
	Retry                        RetryState         `bson:"retry,omitempty" json:"-"`
	Provision                    ProvisionLifecycle `bson:"provision" json:"-"`
	PendingDelete                *DeleteIntent      `bson:"pending_delete,omitempty" json:"-"`
	Delete                       *DeleteLifecycle   `bson:"delete,omitempty" json:"-"`
	LastDeleteResult             *DeleteResult      `bson:"last_delete_result,omitempty" json:"-"`
}

// Clone returns an independently mutable lifecycle snapshot. Repository
// implementations and API readers may retain a Record returned by an earlier
// read, so controller transitions must never mutate slices or pointers shared
// with that snapshot.
func (l Lifecycle) Clone() Lifecycle {
	cloned := l
	if l.ProjectPreparation != nil {
		value := l.ProjectPreparation.Clone()
		cloned.ProjectPreparation = &value
	}
	cloned.RuntimeStoppedAt = cloneTime(l.RuntimeStoppedAt)
	if l.Recovery != nil {
		value := l.Recovery.clone()
		cloned.Recovery = &value
	}
	if l.Incompatibility != nil {
		value := *l.Incompatibility
		value.StoppedAt = cloneTime(value.StoppedAt)
		value.WorkspaceStoppedAt = cloneTime(value.WorkspaceStoppedAt)
		cloned.Incompatibility = &value
	}
	cloned.NextAttemptAt = cloneTime(l.NextAttemptAt)
	cloned.Retry.LastErrorAt = cloneTime(l.Retry.LastErrorAt)
	cloned.Provision.Spec.Tools = append([]Tool(nil), l.Provision.Spec.Tools...)
	cloned.Provision.Spec.AgentEnvironment = append([]string(nil), l.Provision.Spec.AgentEnvironment...)
	cloned.Provision.Spec.ServiceSteps = append([]FrozenServiceStep(nil), l.Provision.Spec.ServiceSteps...)
	for index := range cloned.Provision.Spec.ServiceSteps {
		step := &cloned.Provision.Spec.ServiceSteps[index]
		if step.StartFailure != nil {
			failure := *step.StartFailure
			if failure.ExitCode != nil {
				code := *failure.ExitCode
				failure.ExitCode = &code
			}
			step.StartFailure = &failure
		}
		step.StartRetryAt = cloneTime(step.StartRetryAt)
		step.StartedAt = cloneTime(step.StartedAt)
	}
	cloned.Provision.Spec.Preparation.GitAccess = append([]GitAccess(nil), l.Provision.Spec.Preparation.GitAccess...)
	if identity := l.Provision.Spec.Preparation.GitIdentity; identity != nil {
		copied := *identity
		cloned.Provision.Spec.Preparation.GitIdentity = &copied
	}
	if l.Provision.NoDispatchProof != nil {
		proof := *l.Provision.NoDispatchProof
		cloned.Provision.NoDispatchProof = &proof
	}
	if l.PendingDelete != nil {
		pending := *l.PendingDelete
		cloned.PendingDelete = &pending
	}
	if l.Delete != nil {
		deleting := *l.Delete
		deleting.Report = cloneCloseReport(l.Delete.Report)
		cloned.Delete = &deleting
	}
	if l.LastDeleteResult != nil {
		result := *l.LastDeleteResult
		if l.LastDeleteResult.Report != nil {
			report := cloneCloseReport(*l.LastDeleteResult.Report)
			result.Report = &report
		}
		cloned.LastDeleteResult = &result
	}
	return cloned
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneCloseReport(report CloseReport) CloseReport {
	cloned := report
	cloned.ModifiedFiles = append([]string(nil), report.ModifiedFiles...)
	cloned.UntrackedFiles = append([]string(nil), report.UntrackedFiles...)
	cloned.IgnoredFiles = append([]string(nil), report.IgnoredFiles...)
	cloned.LocalCommits = append([]string(nil), report.LocalCommits...)
	cloned.Stashes = append([]string(nil), report.Stashes...)
	return cloned
}

type LifecycleWriteOutcome string

const (
	LifecycleApplied       LifecycleWriteOutcome = "applied"
	LifecycleConflict      LifecycleWriteOutcome = "conflict"
	LifecycleNotFound      LifecycleWriteOutcome = "not_found"
	LifecycleForceRequired LifecycleWriteOutcome = "force_required"
)

type LifecycleCursor struct {
	NextAttemptAt time.Time
	ID            string
}

type DueSession struct {
	ID            string
	NextAttemptAt time.Time
}

type LifecyclePatch struct {
	Status             *State
	ContainerID        *string
	Failure            *string
	CleanupPending     *bool
	RuntimeProtocol    *string
	RuntimeContract    *string
	RuntimeIncarnation *string
	RuntimeProfile     *appRuntime.ProcessProfile
	RuntimeReachable   *bool
	SandboxImage       *string
	Tools              *[]Tool
	FirstReadyAt       *time.Time
	FirstWorkReadyAt   *time.Time
	RepositoryPath     *string
	ReleaseNamespace   bool
	Lifecycle          Lifecycle
}

// LifecycleRepository is deliberately separate from Repository: controller
// code cannot use status-only/map update methods and projection
// writers cannot mutate lifecycle state.
type LifecycleRepository interface {
	InsertSessionIntent(context.Context, Record, int) (LifecycleWriteOutcome, error)
	RequestSessionDeletion(context.Context, string, string, DeleteOptions, time.Time) (LifecycleWriteOutcome, error)
	// RequestServiceRetry admits a degraded service in an open sandbox owned by
	// the caller and fenced to this generation. The write advances the revision.
	RequestServiceRetry(ctx context.Context, ownerID, id, serviceID string, generation int64, now time.Time) (Record, error)
	ClaimSessionLifecycle(context.Context, string, int64, int64, time.Time) (Record, LifecycleWriteOutcome, error)
	CommitSessionLifecycle(context.Context, string, int64, int64, string, LifecyclePatch, time.Time) (Record, LifecycleWriteOutcome, error)
	ListDueSessionIDs(context.Context, time.Time, LifecycleCursor, int) ([]DueSession, error)
	SessionByID(context.Context, string) (Record, error)
}

type PersistedIntentRepository interface {
	InsertSessionIntentRecord(context.Context, Record, int) (Record, LifecycleWriteOutcome, error)
}

func NewLifecycle(sessionID string, now time.Time) Lifecycle {
	return Lifecycle{
		SchemaVersion: LifecycleSchemaVersion,
		Revision:      1,
		NextAttemptAt: &now,
		Provision: ProvisionLifecycle{
			OperationID: "provision-" + sessionID,
			Step:        StepResolveSpec,
			StartedAt:   now, Deadline: now.Add(10 * time.Minute), StepStartedAt: now, LastProgressAt: now,
		},
	}
}

func (r Record) PublicProvisioningPhase() string {
	if r.Lifecycle.SchemaVersion == LifecycleSchemaVersion && r.Lifecycle.Provision.Step != "" {
		return string(r.Lifecycle.Provision.Step)
	}
	return r.ProvisioningPhase
}
