package runtime

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type OperationIdentity struct {
	InstallationID  string
	SessionID       string
	Role            string
	OperationID     string
	StepID          string
	ToolIndex       int
	ToolName        string
	SpecFingerprint string
	ImageID         string
}

type ProvisioningOutcome string

const (
	OutcomeConfirmed        ProvisioningOutcome = "confirmed"
	OutcomePending          ProvisioningOutcome = "pending"
	OutcomeUnknown          ProvisioningOutcome = "unknown"
	OutcomeNotDispatched    ProvisioningOutcome = "not_dispatched"
	OutcomeRejected         ProvisioningOutcome = "rejected"
	OutcomeIdentityConflict ProvisioningOutcome = "identity_conflict"
	OutcomePermanentFailure ProvisioningOutcome = "permanent_failure"
)

type ProvisioningResult struct {
	Outcome    ProvisioningOutcome
	Sandbox    Sandbox
	ExitCode   *int
	Reason     string
	ObservedAt time.Time
}

type WorkspaceSpec struct {
	SandboxSpec
	OperationID     string
	SpecFingerprint string
}

// ProvisioningSpec is the role-aware create identity shared by persistent
// workspaces and the persistent Codex authentication owner.
type ProvisioningSpec struct {
	SandboxSpec
	OperationID     string
	SpecFingerprint string
}

type ToolInstallerSpec struct {
	Workspace       Sandbox
	Index           int
	Bundle          ToolBundle
	OperationID     string
	StepID          string
	SpecFingerprint string
}

// ProvisioningRuntime exposes idempotent, observable Docker operations. Each
// call performs at most one externally visible lifecycle step.
type ProvisioningRuntime interface {
	EnsureWorkspace(context.Context, WorkspaceSpec) (ProvisioningResult, error)
	ObserveWorkspace(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	EnsureToolInstaller(context.Context, ToolInstallerSpec) (ProvisioningResult, error)
	ObserveToolInstaller(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	RemoveCompletedToolInstaller(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	EnsureInitialWorkspaceStart(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
}

type RoleProvisioningRuntime interface {
	EnsureSandbox(context.Context, ProvisioningSpec) (ProvisioningResult, error)
	ObserveSandbox(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	EnsureToolInstaller(context.Context, ToolInstallerSpec) (ProvisioningResult, error)
	ObserveToolInstaller(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	RemoveCompletedToolInstaller(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
	EnsureInitialStart(context.Context, Sandbox, OperationIdentity) (ProvisioningResult, error)
}

// ProvisioningSpecFreezer snapshots runtime-owned create settings before the
// first Docker side effect. A replacement manager must use the persisted
// result rather than its current process configuration.
type ProvisioningSpecFreezer interface {
	FreezeWorkspaceSpec(SandboxSpec) (SandboxSpec, error)
}

type RoleProvisioningSpecFreezer interface {
	FreezeProvisioningSpec(SandboxSpec) (SandboxSpec, error)
}

type ProcessRuntimeImageVerifier interface {
	VerifyProcessRuntimeImage(context.Context, string) error
}

// LocalImageVerifier checks an exact frozen artifact using the consumer Engine.
// It never pulls, builds, retags or changes the accepted identity.
type LocalImageVerifier interface {
	VerifyLocalImage(context.Context, artifact.LocalImage) error
}

// ImageMaterializer imports upstream service images by immutable manifest digest.
type ImageMaterializer interface {
	EnsureImage(context.Context, string, string) (string, error)
}

type CachedImageMaterializer interface {
	EnsureCachedImage(context.Context, string, string) (string, error)
}

type ServiceResourceSpec struct {
	ContainerID string

	SessionID       string
	OperationID     string
	SpecFingerprint string
	Manifest        environment.Service
}

type ServiceResourceRuntime interface {
	EnsureServiceNetwork(context.Context, string, string, string) (ProvisioningResult, error)
	EnsureServiceVolume(context.Context, ServiceResourceSpec) (ProvisioningResult, error)
	EnsureServiceContainer(context.Context, ServiceResourceSpec) (ProvisioningResult, error)
	ObserveServiceReady(context.Context, ServiceResourceSpec) (ProvisioningResult, error)
	ObserveServiceResource(context.Context, ServiceResourceSpec, string) (ProvisioningResult, error)
	DeleteServiceContainer(context.Context, ServiceResourceSpec) error
	DeleteServiceVolume(context.Context, ServiceResourceSpec) error
	DeleteServiceNetwork(context.Context, string, string, string) error
}

// ServiceStart is a first-start observation of a service container. A
// container awaiting its first start is started; one whose process has
// exited since its start is reported with its exit code and left stopped.
type ServiceStart struct {
	Ready      bool
	Exited     bool
	ExitCode   int
	ObservedAt time.Time
}

// ServiceStartObserver serves a sandbox's first service start and the retry
// of a service that never became ready. Recovery and the health observer of
// a running sandbox keep ObserveServiceReady, which restarts a stopped
// service on every observation. With a ContainerID in the spec the
// observation is tied to that instance, else to the service's name.
type ServiceStartObserver interface {
	ObserveServiceStart(context.Context, ServiceResourceSpec) (ServiceStart, error)
}

// ServiceRunningObserver serves the health observer of a running sandbox
// between readiness checks: like ObserveServiceReady it starts a stopped
// service and reports it pending, but it confirms a running one without
// running its readiness command.
type ServiceRunningObserver interface {
	ObserveServiceRunning(context.Context, ServiceResourceSpec) (ProvisioningResult, error)
}

// ServiceInstanceProbe checks one recorded service container, by the ID in
// the spec, without starting or removing it. A missing or stopped one, or a
// check that finished with a non-zero code, is not ready; an error is no
// answer, except ErrServiceCheckTimedOut.
type ServiceInstanceProbe interface {
	ServiceInstanceReady(context.Context, ServiceResourceSpec) (bool, error)
}

// ServiceDiagnosis explains why a sidecar service is not ready. The runtime
// returns text fields already single-line per entry, bounded and redacted.
type ServiceDiagnosis struct {
	ContainerState  string
	ExitCode        *int
	RestartCount    int
	OOMKilled       bool
	ReadinessExit   *int
	ReadinessOutput string
	LogTail         []string
}

// ServiceDiagnoser is implemented by service runtimes that can explain a
// readiness timeout: container state, the last readiness check and its log.
type ServiceDiagnoser interface {
	DiagnoseService(context.Context, ServiceResourceSpec) (ServiceDiagnosis, error)
}
