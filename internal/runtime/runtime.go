package runtime

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
)

// ErrTerminationUnconfirmed means a process may still be able to mutate its
// sandbox. Callers must quarantine the session instead of making it reusable.
var ErrTerminationUnconfirmed = errors.New("sandbox execution termination was not confirmed")
var ErrSandboxContainerMissing = errors.New("sandbox container is missing")
var ErrSandboxContainerStopped = errors.New("sandbox container stopped unexpectedly")
var ErrSandboxIdentityMismatch = errors.New("sandbox runtime identity mismatch")
var ErrFileNotFound = errors.New("sandbox file is missing")
var ErrFileChanged = errors.New("sandbox file is no longer a bounded regular file")
var ErrFileTooLarge = errors.New("sandbox file exceeds the size limit")
var ErrUnsupportedRuntime = errors.New("sandbox runtime protocol is unsupported")
var ErrRuntimeUpgradeRequired = errors.New("sandbox requires a newer runtime image before starting a new process")

type ToolUnitUnavailable struct {
	Unit artifact.ToolUnit
}

func (*ToolUnitUnavailable) Error() string {
	return "the frozen tool installation is missing or was replaced"
}

// RejectedToolUnit decodes the trusted initializer's exit before any user
// command or agent socket was exposed. The caller supplies the frozen order.
func RejectedToolUnit(sandbox Sandbox, units []artifact.ToolUnit) *ToolUnitUnavailable {
	index := sandbox.ExitCode - 80
	if sandbox.Running || !sandbox.EverStarted || index < 0 || index >= len(units) {
		return nil
	}
	return &ToolUnitUnavailable{Unit: units[index]}
}

type SandboxSpec struct {
	OutputOwnerID      string
	DownloadCacheOwner string
	SessionID          string
	Image              string
	LocalImage         artifact.LocalImage
	NetworkName        string
	ToolBundles        []ToolBundle
	ToolUnits          []artifact.ToolUnit
	Environment        []string
	NestedSandbox      bool
	Role               string
	AgentRuntime       bool
	// CodexAuthProjection mounts the installation-wide access-only credential
	// directory read-only and asks the trusted runtime agent to bind it into the
	// sandbox user's otherwise private CODEX_HOME.
	ClaudeAuthOwner     string
	CodexAuthProjection bool
	// CodexAuthOwner is restricted to the persistent login runtime. It is the
	// only writer of the projection and the only process that receives a refresh
	// token.
	CodexAuthOwner bool
	PrivateHome    *CodexOwnerHome
	// AgentEnvironment is trusted manager configuration, never user input.
	AgentEnvironment []string
}

const (
	RoleWorkspace = "workspace"
	RoleLogin     = "login"
)

// ToolBundle is an immutable OCI image whose /bundle contents are copied into
// the per-session tools volume before the workspace container starts.
type ToolBundle struct {
	Name       string
	Image      string
	LocalImage artifact.LocalImage
}

func (s SandboxSpec) Validate() error {
	if !sessionIDPattern.MatchString(s.SessionID) {
		return errors.New("session ID must be a safe 1-64 character identifier")
	}
	if s.Image == "" {
		return errors.New("sandbox image is required")
	}
	if s.Role != "" && s.Role != RoleWorkspace && s.Role != RoleLogin {
		return errors.New("sandbox role is invalid")
	}
	if s.NetworkName != "" && (s.Role != RoleWorkspace || s.NetworkName != "pandbox-"+s.SessionID+"-services") {
		return errors.New("sandbox service network identity is invalid")
	}
	seen := map[string]bool{}
	for _, tool := range s.ToolBundles {
		if !toolNamePattern.MatchString(tool.Name) || tool.Image == "" || seen[tool.Name] {
			return errors.New("tool bundles must have unique safe names and images")
		}
		seen[tool.Name] = true
	}
	if len(s.ToolUnits) != 0 {
		if !s.AgentRuntime || len(s.ToolBundles) != 0 || s.LocalImage.ImageID != s.Image {
			return errors.New("tool units require the exact runtime base and a persistent runtime")
		}
		if _, err := artifact.ComposeToolLaunch(s.ToolUnits); err != nil {
			return err
		}
	}
	if len(s.AgentEnvironment) > 0 && !s.AgentRuntime {
		return errors.New("agent environment requires the persistent runtime")
	}
	if s.CodexAuthOwner && (s.Role != RoleLogin || !s.AgentRuntime || !s.CodexAuthProjection) {
		return errors.New("codex auth owner requires a persistent login runtime and projection")
	}
	if s.PrivateHome != nil && (!s.CodexAuthOwner || s.PrivateHome.Volume == "" || s.PrivateHome.Generation == "") {
		return errors.New("private home requires a Codex owner")
	}
	if s.PrivateHome != nil {
		generation := ""
		for _, entry := range s.AgentEnvironment {
			if value, ok := strings.CutPrefix(entry, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION="); ok {
				generation = value
			}
		}
		if generation != s.PrivateHome.Generation {
			return errors.New("private home belongs to a different Codex connection")
		}
	}
	for _, entry := range s.AgentEnvironment {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(name, "PANDBOX_RUNTIME_") || value == "" {
			return errors.New("agent environment contains an invalid runtime setting")
		}
	}
	return nil
}

type DisposableVolume struct {
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type Sandbox struct {
	DisposableVolumes  []DisposableVolume `json:"disposable_volumes,omitempty"`
	ContainerID        string
	SessionID          string
	Role               string
	Running            bool
	ExitCode           int
	RuntimeProtocol    string
	RuntimeContract    string
	RuntimeIncarnation string
	OperationID        string
	StepID             string
	SpecFingerprint    string
	ImageID            string
	EverStarted        bool
}

type SessionResources struct {
	SessionID    string  `bson:"session_id" json:"session_id"`
	ContainerID  string  `bson:"container_id" json:"container_id"`
	CPUPercent   float64 `bson:"cpu_percent" json:"cpu_percent"`
	MemoryBytes  uint64  `bson:"memory_bytes" json:"memory_bytes"`
	Status       string  `bson:"status" json:"status"`
	UptimeSecond int64   `bson:"uptime_seconds" json:"uptime_seconds"`
}

type ResourceSnapshot struct {
	CapturedAt                   time.Time          `bson:"captured_at" json:"captured_at"`
	TotalCPUs                    int                `bson:"total_cpus" json:"total_cpus"`
	TotalMemoryBytes             int64              `bson:"total_memory_bytes" json:"total_memory_bytes"`
	RunningContainersMemoryBytes uint64             `bson:"running_containers_memory_bytes" json:"running_containers_memory_bytes"`
	RunningContainersCPUPercent  float64            `bson:"running_containers_cpu_percent" json:"running_containers_cpu_percent"`
	RunningSessions              int                `bson:"running_sessions" json:"running_sessions"`
	Sessions                     []SessionResources `bson:"sessions" json:"sessions"`
}

type ResourceMonitor interface {
	ResourceSnapshot(context.Context) (ResourceSnapshot, error)
}

// FileReader provides bounded reads after validating the complete sandbox
// identity. Implementations must reject links and non-regular files.
type FileReader interface {
	ReadFile(context.Context, Sandbox, string, int64) ([]byte, error)
}

// WorkspaceFileReader reads a bounded regular file confined to /workspace
// in the exact runtime incarnation supplied by the caller.
type WorkspaceFileReader interface {
	ReadWorkspaceFile(context.Context, Sandbox, string, int64) ([]byte, error)
}

// ReadOnlyRunner executes a bounded manager-owned inspection under the
// sandbox process user after checking the complete immutable container
// identity. Implementations must not create a durable runtime execution.
type ReadOnlyRunner interface {
	RunReadOnly(context.Context, Sandbox, RunRequest) (RunResult, error)
}

type RunRequest struct {
	ContainerID string
	Argv        []string
	WorkingDir  string
	Environment []string
	Timeout     time.Duration
	// ProcessMode is trusted caller metadata. Public executions leave it empty;
	// the lifecycle controller uses "initializer" for repository preparation.
	ProcessMode string
}

// ReadOnlyTimings are Docker operation timings without command or resource data.
type ReadOnlyTimings struct {
	IdentityInspect time.Duration
	Inspect         time.Duration
	ExecCreate      time.Duration
	ExecAttach      time.Duration
	Stream          time.Duration
	ExecStatus      time.Duration
}

type RunResult struct {
	ReadOnlyTimings *ReadOnlyTimings
	ExitCode        int
	Status          string
	Reason          string
	Stdout          []byte
	Stderr          []byte
}

// RetentionRuntime stops execution without removing containers, mounts or data.
// A successful return is a fresh exact-identity observation of a retained container.
type RetentionRuntime interface {
	Stop(context.Context, Sandbox) (Sandbox, error)
}

type ServiceRetentionRuntime interface {
	StopServiceContainer(context.Context, ServiceResourceSpec) error
}

type SandboxRuntime interface {
	ResolveImage(context.Context, string) (string, error)
	Create(context.Context, SandboxSpec) (Sandbox, error)
	Inspect(context.Context, string) (Sandbox, error)
	// Delete removes only the container whose complete durable identity matches.
	// A mismatch must fail closed so a stale database record cannot delete a
	// different session's workspace.
	Delete(context.Context, Sandbox) error
	ListManaged(context.Context) ([]Sandbox, error)
	// PutFile copies data only after verifying the complete expected sandbox
	// identity. This protects credentials from stale or corrupt container IDs.
	PutFile(context.Context, Sandbox, string, []byte, int64) error
	Run(context.Context, RunRequest) (RunResult, error)
	RunStream(context.Context, RunRequest, io.Writer, io.Writer) (RunResult, error)
	Check(context.Context) error
}

// CodexAuthProjectionRuntime clears the installation-wide access-only
// projection after its sole writer has been stopped. Implementations must not
// touch private owner credentials or user workspace volumes.
type CodexAuthProjectionRuntime interface {
	// generation fences a delayed cleanup helper from deleting credentials
	// published by a replacement auth owner.
	ClearCodexAuthProjection(context.Context, string, string) error
}

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var toolNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
