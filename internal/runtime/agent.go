package runtime

import (
	"context"
	"io"
	"strings"
	"time"
)

const (
	AgentProtocolV1                     = "pandbox.runtime.v1"
	CapabilityProcessSpecV1             = "process_spec_v1"
	CapabilityTerminalProtocolOwnerV1   = "terminal_protocol_owner_v1"
	CapabilityMultiTerminalV1           = "multi_terminal_v1"
	CapabilityContainerInitReapingV1    = "container_init_reaping_v1"
	CapabilityCodexAuthProjectionV1     = "codex_auth_projection_v1"
	CapabilityCodexAuthOwnerBootstrapV1 = "codex_auth_owner_bootstrap_v1"
	VTProfileV1                         = "pandbox.vt.v1"
)

// CapabilitySandboxMessengerV1 is announced by a runtime agent whose peer
// channel and MCP server carry the messenger between sandboxes.
// It is optional: not part of the required contract, so a sandbox of an
// earlier image keeps working without the messenger.
const CapabilitySandboxMessengerV1 = "sandbox_messenger_v1"

// CapabilityChatFileExportV1 advertises the optional chat file tool and
// its authenticated request on the execution's peer channel.
const CapabilityChatFileExportV1 = "chat_file_export_v1"

// CapabilityUserQuestionsV1 advertises that the peer channel and its MCP
// server carry the question tools V1 defines.
const CapabilityUserQuestionsV1 = "user_questions_v1"

// CapabilityUserMergeRequestsV1 advertises that they also know request_merge.
const CapabilityUserMergeRequestsV1 = "user_merge_requests_v1"

type ProcessProfile struct {
	Version    int      `json:"version" bson:"version"`
	ID         string   `json:"id" bson:"id"`
	Digest     string   `json:"digest" bson:"digest"`
	User       string   `json:"user" bson:"user"`
	UID        uint32   `json:"uid" bson:"uid"`
	GID        uint32   `json:"gid" bson:"gid"`
	Groups     []uint32 `json:"groups" bson:"groups"`
	Home       string   `json:"home" bson:"home"`
	Shell      string   `json:"shell" bson:"shell"`
	Path       string   `json:"path" bson:"path"`
	Locale     string   `json:"locale" bson:"locale"`
	ConfigHome string   `json:"config_home,omitempty" bson:"config_home,omitempty"`
	CodexHome  string   `json:"codex_home,omitempty" bson:"codex_home,omitempty"`
}

type AgentIdentity struct {
	RuntimePID       int                    `json:"runtime_pid,omitempty"`
	Protocol         string                 `json:"protocol"`
	Contract         string                 `json:"contract"`
	InstallationID   string                 `json:"installation_id"`
	SessionID        string                 `json:"session_id"`
	Role             string                 `json:"role"`
	Incarnation      string                 `json:"incarnation"`
	Capabilities     []string               `json:"capabilities,omitempty"`
	CgroupCapability *AgentCgroupCapability `json:"cgroup,omitempty"`
	ProcessProfile   *ProcessProfile        `json:"process_profile,omitempty"`
	VTProfile        string                 `json:"vt_profile,omitempty"`
	CodexAuthOwner   *CodexAuthOwnerContext `json:"codex_auth_owner,omitempty"`
}

type CodexAuthOwnerContext struct {
	Version     int    `json:"version"`
	Generation  string `json:"generation"`
	PrivateHome string `json:"private_home"`
	AuthFile    string `json:"auth_file"`
}

func (c *CodexAuthOwnerContext) Valid(generation string) bool {
	return c != nil && c.Version == 1 && c.Generation == generation &&
		c.PrivateHome == "/home/sandbox/.codex-owner" && c.AuthFile == "/home/sandbox/.codex-owner/auth.json"
}

type AgentCgroupCapability struct {
	WorkloadPIDsLimit  any      `json:"workload_pids_limit"`
	SandboxPIDsLimit   any      `json:"sandbox_pids_limit"`
	PIDPolicy          string   `json:"pid_policy"`
	AncestorVisibility string   `json:"ancestor_visibility"`
	Version            string   `json:"cgroup_version"`
	Type               string   `json:"cgroup_type"`
	KernelKill         bool     `json:"cgroup_kill"`
	AtomicLaunch       bool     `json:"atomic_launch"`
	InitReaping        bool     `json:"container_init_reaping"`
	PayloadUID         uint32   `json:"payload_uid"`
	PayloadGID         uint32   `json:"payload_gid"`
	Groups             []string `json:"groups,omitempty"`
	Kernel             string   `json:"kernel"`
}

func (i AgentIdentity) Matches(sandbox Sandbox, installationID string) bool {
	return i.Protocol == AgentProtocolV1 && i.Contract == ContractDigestForRole(i.Role) && i.MatchesOwnership(sandbox, installationID)
}

func (i AgentIdentity) MatchesOwnership(sandbox Sandbox, installationID string) bool {
	return i.InstallationID == installationID &&
		i.SessionID == sandbox.SessionID && i.Role == sandbox.Role && i.Incarnation != "" &&
		(sandbox.RuntimeIncarnation == "" || i.Incarnation == sandbox.RuntimeIncarnation)
}

func (i AgentIdentity) SupportsCurrentContract() bool {
	return i.Protocol == AgentProtocolV1 && i.Contract == ContractDigestForRole(i.Role) && i.hasCurrentCapabilities() &&
		i.VTProfile == VTProfileV1 && i.ProcessProfile != nil &&
		i.ProcessProfile.Version == safeProcessContract.Version && i.ProcessProfile.ID == safeProcessContract.ID && i.ProcessProfile.Digest != "" &&
		i.ProcessProfile.User == safeProcessContract.User && i.ProcessProfile.UID == safeProcessContract.UID && i.ProcessProfile.GID == safeProcessContract.GID && len(i.ProcessProfile.Groups) == 0 &&
		i.ProcessProfile.Home == safeProcessContract.Home && i.ProcessProfile.Shell == safeProcessContract.Shell &&
		validProfilePath(i.ProcessProfile.Path) && i.ProcessProfile.Locale == safeProcessContract.Locale &&
		validProfileDirectory(i.ProcessProfile.Home, i.ProcessProfile.ConfigHome, ".config") &&
		validProfileDirectory(i.ProcessProfile.Home, i.ProcessProfile.CodexHome, ".codex")
}

func validProfileDirectory(home, value, fallback string) bool {
	if value == "" {
		value = home + "/" + fallback
	}
	return strings.HasPrefix(value, home+"/") && !strings.Contains(value, "\x00")
}

func (i AgentIdentity) MatchesProcessProfile(profile *ProcessProfile) bool {
	return i.ProcessProfile != nil && profile != nil && profile.ID != "" && profile.Digest != "" &&
		i.ProcessProfile.ID == profile.ID && i.ProcessProfile.Digest == profile.Digest
}

// ProcessIdentity performs the authenticated current-contract handshake before
// accepting any managed process.
func ProcessIdentity(ctx context.Context, runtime AgentRuntime, sandbox Sandbox) (AgentIdentity, error) {
	ctx = ControlContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	bridge, err := runtime.OpenAgent(ctx, sandbox)
	if err != nil {
		return AgentIdentity{}, err
	}
	identity := bridge.Identity()
	if closeErr := bridge.Close(); closeErr != nil {
		return AgentIdentity{}, closeErr
	}
	if !identity.SupportsCurrentContract() {
		return AgentIdentity{}, ErrRuntimeUpgradeRequired
	}
	return identity, nil
}

func (i AgentIdentity) HasCapability(expected string) bool {
	for _, capability := range i.Capabilities {
		if capability == expected {
			return true
		}
	}
	return false
}

// AgentBridge is a bounded, authenticated connection to the process-owning
// agent. Closing it detaches transport only; it never terminates a payload.
type AgentBridge interface {
	Identity() AgentIdentity
	Send(context.Context, any) error
	Receive(context.Context, any) error
	io.Closer
}

type AgentRuntime interface {
	OpenAgent(context.Context, Sandbox) (AgentBridge, error)
}

type FencedAgentRuntime interface {
	AgentRuntime
	SetManagerAuthorityProvider(func() ManagerAuthority)
}

// AgentRuntimeConfig contains bounded, non-secret limits injected into newly
// created agent containers. Existing sandboxes keep the limits of their image
// and incarnation until the owner explicitly replaces them.
type AgentRuntimeConfig struct {
	MaxExecutions     int
	MaxTerminals      int
	ScrollbackLines   int
	ClientQueueBytes  int
	WorkQueueBytes    int
	WorkQueueItems    int
	LiveBacklogBytes  int
	ParserReplayBytes int
}

type ConfigurableAgentRuntime interface {
	ConfigureAgentRuntime(AgentRuntimeConfig) error
}

// ManagerAuthority is a conservative, locally enforceable projection of the
// latest Mongo-backed lease confirmation. A repeated revision never extends
// NotAfter; only a successful store renewal can issue a newer revision.
type ManagerAuthority struct {
	Generation uint64
	Revision   uint64
	NotAfter   time.Time
}

func validProfilePath(value string) bool {
	found := false
	for _, directory := range strings.Split(value, ":") {
		if !strings.HasPrefix(directory, "/") || strings.ContainsAny(directory, "\x00\r\n") || strings.Contains(directory, "/../") {
			return false
		}
		if directory == "/opt/pandbox/tools/bin" {
			found = true
		}
	}
	return found
}

// ExecutionObservation projects evidence, independently of process lifecycle.
type ExecutionObservation struct {
	ExecutionID         string     `json:"execution_id,omitempty" bson:"execution_id,omitempty"`
	State               string     `json:"observation_state" bson:"observation_state"`
	LastProviderEventAt *time.Time `json:"last_provider_event_at,omitempty" bson:"last_provider_event_at,omitempty"`
	LastProgressAt      *time.Time `json:"last_progress_at,omitempty" bson:"last_progress_at,omitempty"`
	PendingBoundary     string     `json:"pending_boundary,omitempty" bson:"pending_boundary,omitempty"`
	// PendingSince is the start of the oldest still-pending operation of
	// PendingBoundary; absent when no boundary is pending or its start is unknown.
	PendingSince      *time.Time         `json:"pending_since,omitempty" bson:"pending_since,omitempty"`
	PendingOperations []PendingOperation `json:"pending_operations,omitempty" bson:"pending_operations,omitempty"`
	DiagnosticID      string             `json:"diagnostic_id,omitempty" bson:"diagnostic_id,omitempty"`
}

// PendingOperation is one still-pending operation: its boundary kind and start
// time, never its identity, name or input. The runtime reports at most 16.
type PendingOperation struct {
	Boundary  string    `json:"boundary" bson:"boundary"`
	StartedAt time.Time `json:"started_at" bson:"started_at"`
}

type bridgePurposeKey struct{}
type metadataPurposeKey struct{}

// MetadataContext reserves a single long-lived sandbox subscription without
// consuming the observation or terminal control channel budgets.
func MetadataContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataPurposeKey{}, true)
}
func IsMetadataContext(ctx context.Context) bool {
	value, _ := ctx.Value(metadataPurposeKey{}).(bool)
	return value
}

// ControlContext reserves finite control capacity separately from long streams.
func ControlContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, bridgePurposeKey{}, true)
}
func IsControlContext(ctx context.Context) bool {
	value, _ := ctx.Value(bridgePurposeKey{}).(bool)
	return value
}
