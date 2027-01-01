package integrations

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/openai"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const (
	maxLoginOutput             = 64 << 10
	codexDisconnectTimeout     = 30 * time.Second
	codexGracefulRevokeTimeout = 2 * time.Second
	codexLoginFinalizeRetry    = 500 * time.Millisecond
)

// ErrLoginFlowNotFound means no durable or in-memory login generation exists.
var ErrLoginFlowNotFound = errors.New("login flow not found")

type GitLabValidator interface {
	ValidateToken(context.Context, string) error
}

// GitHubValidator checks a github.com personal access token.
type GitHubValidator interface {
	ValidateToken(context.Context, string) (github.TokenKind, error)
}

type OwnerSessionVersions interface {
	SessionVersion(context.Context, string) (int64, error)
}

type ToolCatalog interface {
	ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error)
}

// artifactUseConfirmer confirms a stored binding before its image is used.
type artifactUseConfirmer interface {
	ConfirmArtifactUse(context.Context, artifact.Ref) (bool, error)
}

type Status struct {
	Claude ClaudeConnectionStatus `json:"claude_connection"`
	GitLab bool                   `json:"gitlab"`
	GitHub bool                   `json:"github"`
	// OpenAI is the user's key for browser voice transcription only. It is
	// not an agent or capability and is never delivered to a Sandbox.
	OpenAI          bool                  `json:"openai"`
	VoiceMaxSeconds int                   `json:"voice_max_seconds"`
	Codex           CodexConnectionStatus `json:"codex_connection"`
}

type CodexConnectionStatus struct {
	CanLaunch              bool `json:"can_launch"`
	runtimeIncompatibility *appRuntime.RuntimeIncompatibility
	// restartedIncarnation is the new runtime incarnation of an active owner
	// whose runtime agent restarted (adoptableOwnerRestart); set only on a
	// status read from it whose generation matched.
	restartedIncarnation string
	InstanceID           string                    `json:"instance_id,omitempty"`
	RecoveryReason       string                    `json:"recovery_reason,omitempty"`
	State                string                    `json:"state"`
	Reason               string                    `json:"reason"`
	Generation           string                    `json:"generation,omitempty"`
	RuntimeRevision      int64                     `json:"runtime_revision,omitempty"`
	Revision             int64                     `json:"revision,omitempty"`
	CredentialsSaved     bool                      `json:"credentials_saved,omitempty"`
	CredentialRevision   int64                     `json:"credential_revision,omitempty"`
	CheckedAt            *time.Time                `json:"checked_at"`
	LastSuccessAt        *time.Time                `json:"last_success_at,omitempty"`
	FreshUntil           *time.Time                `json:"fresh_until,omitempty"`
	FreshForMS           int64                     `json:"fresh_for_ms,omitempty"`
	AccessExpiresAt      *time.Time                `json:"access_expires_at,omitempty"`
	SubscriptionLimits   *agents.SubscriptionUsage `json:"subscription_limits,omitempty"`
}

type codexOwnerStatusResponse struct {
	appRuntime.AgentMessage
	Status struct {
		State              string     `json:"state"`
		Reason             string     `json:"reason"`
		Generation         string     `json:"generation"`
		Revision           int64      `json:"revision"`
		CredentialRevision int64      `json:"credential_revision"`
		CheckedAt          *time.Time `json:"checked_at"`
		LastSuccessAt      *time.Time `json:"last_success_at"`
		FreshUntil         *time.Time `json:"fresh_until"`
		AccessExpiresAt    *time.Time `json:"access_expires_at"`
	} `json:"status"`
}

func (r *codexOwnerStatusResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

type codexOwnerRevokeResponse struct {
	appRuntime.AgentMessage
	Revoked bool `json:"revoked"`
}

func (r *codexOwnerRevokeResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

type LoginFlow struct {
	ID              string           `json:"id"`
	Status          string           `json:"status"`
	Output          string           `json:"-"`
	Error           string           `json:"error,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	Stage           string           `json:"stage,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	RestartRequired bool             `json:"restart_required,omitempty"`
	TerminalID      string           `json:"terminal_id,omitempty"`
	Terminal        *terminal.Record `json:"terminal,omitempty"`
}

type flowState struct {
	ownerID           string
	ownerVersion      int64
	generation        uint64
	authGeneration    string
	sandboxID         string
	containerID       string
	connection        *credentials.Record
	flow              LoginFlow
	completedAt       time.Time
	cancelRequested   bool
	authorityRevoked  bool
	verifiedHealth    *CodexConnectionStatus
	recoveryOperation string
	cancel            context.CancelFunc
}

type acceptedLoginOutcome uint8

const (
	acceptedLoginPending acceptedLoginOutcome = iota
	acceptedLoginAuthorized
	acceptedLoginConnected
	acceptedLoginRevoked
	acceptedLoginCanceled
)

// CodexLoginBoundary is the external Codex CLI boundary. Production uses the
// managed runtime implementation below; integration tests may replace only
// this boundary while retaining the real runtime bootstrap, identity,
// verification, projection, and durable commit paths.
type CodexLoginBoundary interface {
	DeviceLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string, io.Writer, io.Writer) (appRuntime.RunResult, error)
	VerifyLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string) (appRuntime.RunResult, error)
}

type durableCodexLoginBoundary interface {
	DeviceLoginIdentified(context.Context, appRuntime.AgentRuntime, appRuntime.Sandbox, string, string, string, io.Writer, io.Writer) (appRuntime.RunResult, error)
}

// codexLoginAgentEnvironment lets an external authorization boundary declare
// trusted runtime settings required to reach that boundary. Production device
// login does not implement it; the Docker E2E uses it only to exclude its
// loopback provider from the runner proxy. Generation remains service-owned.
type codexLoginAgentEnvironment interface {
	CodexLoginAgentEnvironment() []string
}

// codexLoginTerminalFixture is restricted to integration tests at the
// external CLI/provider boundary. Production always uses CodexAuthArgv.
type codexLoginTerminalFixture interface {
	PrepareLoginTerminal(context.Context, appRuntime.AgentRuntime, appRuntime.Sandbox, string) ([]string, []string, error)
}

type managedCodexLoginBoundary struct{}

func (managedCodexLoginBoundary) DeviceLoginIdentified(ctx context.Context, runtime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home, id, fingerprint string, stdout, stderr io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.ObserveManagedStreamIdentified(ctx, runtime, sandbox, id, fingerprint, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: appRuntime.CodexAuthArgv("login", "--device-auth"), WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 15 * time.Minute}, stdout, stderr)
}

func (managedCodexLoginBoundary) DeviceLogin(ctx context.Context, _ appRuntime.SandboxRuntime, runtime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string, stdout, stderr io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.RunManagedStream(ctx, runtime, sandbox, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: appRuntime.CodexAuthArgv("login", "--device-auth"), WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 15 * time.Minute}, stdout, stderr)
}

func (managedCodexLoginBoundary) VerifyLogin(ctx context.Context, _ appRuntime.SandboxRuntime, runtime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string) (appRuntime.RunResult, error) {
	return appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: appRuntime.CodexAuthArgv("login", "status"), WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 10 * time.Second})
}

type Service struct {
	claudeWake             chan struct{}
	claudeFailures         map[claudeFailureKey]struct{}
	limitStore             SubscriptionLimitStore
	limitExecutions        executionLookup
	limitReports           map[limitReportKey][]agents.SubscriptionWindow
	limitWake              chan struct{}
	claudeSessionWatchers  map[string]map[chan struct{}]struct{}
	claudeCheckSessions    claudeCheckSessions
	claudeCheckRepository  claudeCheckRepository
	claudeChecks           map[string]bool
	claudeImage            string
	claudeSessions         claudeSessions
	connectionDiagnostics  diagnostics.Window
	codexHealthDiagnostics codexHealthDiagnostics

	ctx                 context.Context
	mutationCtx         context.Context
	cancel              context.CancelFunc
	credentials         *credentials.Service
	gitlab              GitLabValidator
	github              GitHubValidator
	owners              OwnerSessionVersions
	runtime             appRuntime.SandboxRuntime
	agentRuntime        appRuntime.AgentRuntime
	provisioningRuntime appRuntime.RoleProvisioningRuntime
	provisioningFreezer appRuntime.RoleProvisioningSpecFreezer
	connections         codexConnectionRepository
	loginBoundary       CodexLoginBoundary
	loginTerminals      *terminal.Service
	toolCatalog         ToolCatalog
	logger              *slog.Logger
	mu                  sync.Mutex
	flows               map[string]*flowState
	codexGeneration     map[string]uint64
	ownerCommitMu       map[string]*sync.Mutex
	disconnectTimeout   time.Duration
	revokeTimeout       time.Duration
	notifyMu            sync.RWMutex
	onChange            func(string)
	workspaceWatchers   map[string]map[chan struct{}]struct{}
	coordinatorWake     chan struct{}
	coordinatorStarted  bool
	coordinatorOneShot  bool
	coordinatorRunMu    sync.Mutex
	managerGeneration   int64
	wg                  sync.WaitGroup
	stopping            bool
}

func (s *Service) SetLoginTerminalService(service *terminal.Service) error {
	if service == nil {
		return errors.New("login terminal service is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.coordinatorStarted || len(s.flows) != 0 {
		return errors.New("login terminal service cannot change after lifecycle start")
	}
	s.loginTerminals = service
	return nil
}

func (s *Service) ResolveLoginTerminalTarget(ctx context.Context, ownerID, generation string) (terminal.RuntimeTarget, error) {
	stored, err := s.connections.load(ctx, ownerID)
	if err != nil {
		return terminal.RuntimeTarget{}, err
	}
	metadata := normalizeCodexConnection(stored.Metadata)
	if metadata.Generation != generation || metadata.ContainerID == "" || metadata.RuntimeIncarnation == "" ||
		(metadata.Phase != connectionAuthorizing && metadata.Phase != connectionVerifying && metadata.Phase != connectionClosing) {
		return terminal.RuntimeTarget{}, terminal.ErrNotFound
	}
	if metadata.Incompatibility != nil {
		return terminal.RuntimeTarget{}, appRuntime.ErrUnsupportedRuntime
	}
	sandbox := codexOwnerIdentity(metadata)
	bridge, err := s.agentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return terminal.RuntimeTarget{}, err
	}
	identity := bridge.Identity()
	_ = bridge.Close()
	if identity.SessionID != metadata.SessionID || identity.Role != appRuntime.RoleLogin || identity.Incarnation != metadata.RuntimeIncarnation || !identity.CodexAuthOwner.Valid(metadata.Generation) {
		return terminal.RuntimeTarget{}, terminal.ErrNotFound
	}
	return terminal.RuntimeTarget{Sandbox: sandbox, Protocol: appRuntime.AgentProtocolV1, Reachable: true, ProcessProfile: identity.ProcessProfile}, nil
}

func NewServiceWithCatalog(ctx, mutationCtx context.Context, credentialService *credentials.Service, gitlab GitLabValidator, owners OwnerSessionVersions, runtime appRuntime.SandboxRuntime, catalog ToolCatalog, logger *slog.Logger) (*Service, error) {
	if catalog == nil {
		return nil, errors.New("tool catalog is required")
	}
	service, err := newService(ctx, mutationCtx, credentialService, gitlab, owners, runtime, logger)
	if err != nil {
		return nil, err
	}
	service.toolCatalog = catalog
	return service, nil
}

func newService(ctx, mutationCtx context.Context, credentialService *credentials.Service, gitlab GitLabValidator, owners OwnerSessionVersions, runtime appRuntime.SandboxRuntime, logger *slog.Logger) (*Service, error) {
	if ctx == nil || mutationCtx == nil || credentialService == nil || gitlab == nil || owners == nil || runtime == nil || logger == nil {
		return nil, errors.New("integration service dependencies are required")
	}
	agentRuntime, ok := runtime.(appRuntime.AgentRuntime)
	if !ok {
		return nil, errors.New("integration service requires the managed agent runtime")
	}
	provisioningRuntime, ok := runtime.(appRuntime.RoleProvisioningRuntime)
	if !ok {
		return nil, errors.New("integration service requires role-aware provisioning runtime")
	}
	provisioningFreezer, ok := runtime.(appRuntime.RoleProvisioningSpecFreezer)
	if !ok {
		return nil, errors.New("integration service requires role-aware provisioning spec freezer")
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	service := &Service{ctx: serviceCtx, mutationCtx: mutationCtx, cancel: cancel, credentials: credentialService, connections: codexConnectionRepository{credentials: credentialService}, gitlab: gitlab, owners: owners, runtime: runtime, agentRuntime: agentRuntime, provisioningRuntime: provisioningRuntime, provisioningFreezer: provisioningFreezer, loginBoundary: managedCodexLoginBoundary{}, logger: logger, flows: map[string]*flowState{}, codexGeneration: map[string]uint64{}, ownerCommitMu: map[string]*sync.Mutex{}, disconnectTimeout: codexDisconnectTimeout, revokeTimeout: codexGracefulRevokeTimeout, coordinatorWake: make(chan struct{}, 1), claudeWake: make(chan struct{}, 1), limitWake: make(chan struct{}, 1)}
	return service, nil
}

// StartCoordinator starts startup recovery and periodic health observation.
// Production wiring calls it after all optional boundaries are configured.
func (s *Service) StartCoordinator() {
	s.mu.Lock()
	if s.coordinatorStarted || s.stopping {
		s.mu.Unlock()
		return
	}
	s.coordinatorStarted = true
	s.wg.Add(4)
	s.mu.Unlock()
	go s.runCodexConnectionCoordinator()
	go s.runClaudeCoordinator()
	go s.runLimitRecorder()
	go s.runCodexLimitPoller()
}

func (s *Service) SetManagerGeneration(generation int64) error {
	if generation <= 0 {
		return errors.New("manager generation must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.coordinatorStarted || len(s.flows) != 0 {
		return errors.New("manager generation cannot change after lifecycle start")
	}
	s.managerGeneration = generation
	return nil
}

// SetCodexLoginBoundary replaces only the external CLI interaction boundary.
// It must be configured before a login starts; runtime bootstrap, identity,
// owner verification, projection, and durable persistence remain production
// responsibilities.
func (s *Service) SetCodexLoginBoundary(boundary CodexLoginBoundary) error {
	if boundary == nil {
		return errors.New("codex login boundary is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.flows) != 0 {
		return errors.New("codex login boundary cannot change after login starts")
	}
	s.loginBoundary = boundary
	return nil
}

func (s *Service) guardMutation(ctx context.Context) (context.Context, func()) {
	guarded, cancel := context.WithCancel(ctx)
	if s.mutationCtx.Err() != nil {
		cancel()
	}
	stop := context.AfterFunc(s.mutationCtx, cancel)
	return guarded, func() { stop(); cancel() }
}

func (s *Service) Status(ctx context.Context, ownerID string) (result Status, resultErr error) {
	defer func() { result.Codex.CanLaunch = result.Codex.State == "connected" }()
	start := time.Now()
	reasonOrigin := "persisted_projection"
	readStage := "credential_inventory"
	defer func() {
		attrs := append(ConnectionLogAttrs(result.Codex), slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("reason_origin", reasonOrigin), slog.String("stage", readStage), slog.Time("started_at", start), slog.Time("completed_at", time.Now()), slog.Duration("duration_ms", time.Since(start)))
		s.connectionObservation(ctx, ownerID+":projection", "codex_connection_projection", result.Codex.Generation+"/"+result.Codex.State+"/"+diagnostics.ConnectionReason(result.Codex.Reason)+"/"+readStage, attrs, resultErr)
	}()
	records, err := s.credentials.List(ctx, ownerID)
	if err != nil {
		return Status{}, err
	}
	status := Status{VoiceMaxSeconds: openai.MaxRecordingSeconds, Codex: CodexConnectionStatus{State: "not_connected"}}
	status.Claude, err = s.claudeStatus(ctx, ownerID)
	if err != nil {
		return Status{}, err
	}
	hasLegacyCodex := false
	for _, record := range records {
		switch record.Kind {
		case "gitlab":
			if record.Name == "default" {
				status.GitLab = true
			}
		case "github":
			if record.Name == "default" {
				status.GitHub = true
			}
		case "openai":
			if record.Name == "default" {
				status.OpenAI = true
			}
		case agents.Codex:
			if record.Name == "default" {
				hasLegacyCodex = true
			}
		}
	}
	readStage = "connection_metadata"
	metadataRaw, metadataErr := s.credentials.Get(ctx, ownerID, agents.Codex, "connection")
	if errors.Is(metadataErr, credentials.ErrNotFound) {
		if hasLegacyCodex {
			status.Codex = CodexConnectionStatus{State: "reconnect_required", Reason: "migration_required", CredentialsSaved: true}
		}
		return status, nil
	}
	if metadataErr != nil {
		return Status{}, metadataErr
	}
	readStage = "connection_decode"
	var metadata codexConnectionMetadata
	if json.Unmarshal(metadataRaw, &metadata) != nil || metadata.Generation == "" || metadata.SessionID == "" {
		status.Codex = CodexConnectionStatus{State: "unavailable", Reason: "connection_metadata_invalid"}
		return status, nil
	}
	readStage = "projection_select"
	metadata = normalizeCodexConnection(metadata)
	status.Codex = codexConnectionReadStatus(metadata, time.Now().UTC())
	status.Codex.SubscriptionLimits = s.shownLimits(ctx, ownerID, agents.Codex, metadata.limitsAccount())
	if metadata.Health != nil && metadata.Health.Status.State != status.Codex.State {
		reasonOrigin = "manager_freshness"
	}
	return status, nil
}

func codexConnectionReadStatus(metadata codexConnectionMetadata, now time.Time) CodexConnectionStatus {
	base := CodexConnectionStatus{Generation: metadata.Generation, Revision: metadata.Revision, InstanceID: metadata.RuntimeIncarnation}
	base.CredentialsSaved = metadata.Phase != connectionClosed &&
		(metadata.Acceptance == codexAcceptanceAccepted || metadata.Phase == connectionActive)
	switch metadata.Phase {
	case connectionClosing:
		base.State, base.Reason = "unavailable", "disconnecting"
		return base
	case connectionRecovering:
		base.State, base.Reason = "checking", "owner_recovering"
		if metadata.Recovery != nil && metadata.Recovery.BlockedReason != "" {
			base.State, base.Reason = "unavailable", "owner_recovery_blocked"
			base.RecoveryReason = metadata.Recovery.BlockedReason
		}
		return base
	case connectionProvisioning:
		base.State = "checking"
		switch metadata.Step {
		case stepResolveSpec:
			base.Reason = "preparing_sign_in_environment"
		case stepEnsureContainer:
			base.Reason = "owner_starting"
		case stepEnsureTools, stepObserveTools, stepRecordTools, stepCleanupTools:
			base.Reason = "installing_codex"
		default:
			base.Reason = "owner_starting"
		}
		return base
	case connectionAuthorizing:
		base.State, base.Reason = "checking", "waiting_for_sign_in"
		return base
	case connectionVerifying:
		base.State, base.Reason = "checking", "login_finalization_pending"
		return base
	case connectionActive:
		if metadata.Health == nil {
			base.State, base.Reason = "checking", "owner_check_pending"
			return base
		}
		status := metadata.Health.Status
		status.CredentialsSaved = base.CredentialsSaved
		status.RuntimeRevision = metadata.Health.Status.Revision
		status.Generation, status.Revision, status.InstanceID = metadata.Generation, metadata.Revision, metadata.RuntimeIncarnation
		if status.State == "connected" {
			if status.FreshUntil == nil || !now.Before(*status.FreshUntil) || status.AccessExpiresAt == nil || !now.Before(*status.AccessExpiresAt) {
				status.State, status.Reason = "unavailable", "verification_stale"
				status.FreshForMS = 0
			} else {
				status.FreshForMS = max(0, status.FreshUntil.Sub(now).Milliseconds())
			}
		}
		return status
	case connectionClosed:
		base.State = "not_connected"
		if metadata.Incompatibility != nil {
			base.Reason = "authorization_required_after_update"
		}
		return base
	case connectionFailed:
		base.State, base.Reason = "reconnect_required", metadata.Retry.Reason
		return base
	default:
		base.State, base.Reason = "unavailable", "connection_metadata_invalid"
		return base
	}
}

func (s *Service) requestCodexOwnerStatus(ctx context.Context, metadata codexConnectionMetadata, checkNow bool) CodexConnectionStatus {
	status, _ := s.observeCodexOwnerStatus(ctx, metadata, checkNow)
	return status
}

var errCodexOwnerResponseMismatch = errors.New("owner status response request does not match")

func (s *Service) observeCodexOwnerStatus(ctx context.Context, metadata codexConnectionMetadata, checkNow bool) (observed CodexConnectionStatus, _ error) {
	trace := newOwnerReadTrace(metadata)
	defer func() { s.logOwnerRead(ctx, trace, observed) }()
	unavailable := func(reason string) CodexConnectionStatus {
		return CodexConnectionStatus{State: "unavailable", Reason: reason, Generation: metadata.Generation}
	}
	sandbox := codexOwnerIdentity(metadata)
	bridge, err := s.agentRuntime.OpenAgent(ctx, sandbox)
	restarted := ""
	if err != nil && errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
		check := "not_adoptable"
		if adoptableOwnerRestart(metadata) {
			// Preserve the original identity evidence separately. The retry's
			// result determines the status and the final failure class.
			trace.recordStage(ownerReadPinnedBridgeStage, err)
			var actual appRuntime.AgentIdentity
			bridge, actual, check, err = s.openRestartedCodexOwner(ctx, metadata)
			trace.attributes = append(trace.attributes, slog.String("observed_runtime_incarnation", diagnostics.ID(actual.Incarnation)), slog.Bool("observed_session_matches", actual.SessionID == metadata.SessionID), slog.Bool("observed_role_matches", actual.Role == appRuntime.RoleLogin))
			if bridge != nil {
				restarted = actual.Incarnation
			}
		}
		trace.attributes = append(trace.attributes, slog.String("owner_restart_check", check), slog.String("expected_runtime_incarnation", diagnostics.ID(metadata.RuntimeIncarnation)))
	}
	trace.stage("bridge_open", err)
	if err != nil {
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(err, &incompatible) {
			return CodexConnectionStatus{State: "unavailable", Reason: "owner_runtime_incompatible", Generation: metadata.Generation, runtimeIncompatibility: incompatible}, err
		}
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) || errors.Is(err, appRuntime.ErrSandboxContainerStopped) {
			return unavailable("owner_missing"), err
		}
		return unavailable("owner_unavailable"), err
	}
	identity := bridge.Identity()
	defer bridge.Close()
	trace.attributes = append(trace.attributes, slog.String("runtime_incarnation", diagnostics.ID(identity.Incarnation)))
	if !identity.HasCapability(appRuntime.CapabilityCodexAuthProjectionV1) {
		trace.stage("capability_identity", errors.New("unsupported capability"))
		return unavailable("owner_status_unsupported"), trace.failure
	}
	trace.stage("capability_identity", nil)
	sandbox.RuntimeIncarnation = identity.Incarnation
	requestType := "codex.auth.status"
	if checkNow {
		requestType = "codex.auth.check"
	}
	requestID := appRuntime.NewRequestID(requestType)
	trace.attributes = append(trace.attributes, slog.String("runtime_request_id", requestID), slog.String("operation", requestType))
	if err := bridge.Send(ctx, map[string]any{"type": requestType, "request_id": requestID, "runtime_incarnation": identity.Incarnation}); err != nil {
		trace.stage("request_send", err)
		return unavailable("owner_unavailable"), err
	}
	trace.stage("request_send", nil)
	var response codexOwnerStatusResponse
	receiveErr := bridge.Receive(ctx, &response)
	trace.stage("response_receive_decode", receiveErr)
	if receiveErr != nil {
		return unavailable("owner_unavailable"), receiveErr
	}
	if response.RequestID != requestID {
		trace.attributes = append(trace.attributes, slog.Bool("response_request_matches", false))
		trace.stage("response_identity", errCodexOwnerResponseMismatch)
		return unavailable("owner_unavailable"), errCodexOwnerResponseMismatch
	}
	if response.Type == "error" {
		err := &appRuntime.AgentError{Code: safeRuntimeErrorCode(response.Code), Retryable: response.Retryable}
		trace.attributes = append(trace.attributes, slog.Bool("response_request_matches", true), slog.Bool("runtime_reported_error", true))
		trace.stage("response_identity", err)
		return unavailable("owner_unavailable"), err
	}
	wire := response.Status
	if wire.Generation != metadata.Generation {
		trace.stage("generation_validation", errors.New("generation mismatch"))
		return unavailable("owner_generation_mismatch"), trace.failure
	}
	trace.stage("generation_validation", nil)
	trace.attributes = append(trace.attributes, slog.String("runtime_state", diagnostics.ConnectionState(wire.State)), slog.String("runtime_reason_code", diagnostics.ConnectionReason(wire.Reason)))
	instance := metadata.RuntimeIncarnation
	if restarted != "" {
		instance = restarted
	}
	status := CodexConnectionStatus{
		restartedIncarnation: restarted,
		State:                wire.State, Reason: wire.Reason, Generation: wire.Generation, InstanceID: instance,
		Revision: wire.Revision, CredentialRevision: wire.CredentialRevision,
		CheckedAt: utcTime(wire.CheckedAt), LastSuccessAt: utcTime(wire.LastSuccessAt),
		FreshUntil: utcTime(wire.FreshUntil), AccessExpiresAt: utcTime(wire.AccessExpiresAt),
	}
	switch status.State {
	case "checking", "unavailable", "reconnect_required":
	case "connected":
		now := time.Now().UTC()
		if status.FreshUntil == nil || !now.Before(*status.FreshUntil) || status.AccessExpiresAt == nil || !now.Before(*status.AccessExpiresAt) {
			status.State, status.Reason = "unavailable", "verification_stale"
		} else {
			status.FreshForMS = max(0, status.FreshUntil.Sub(now).Milliseconds())
		}
	default:
		status.State, status.Reason = "unavailable", "owner_status_invalid"
	}
	trace.stage("freshness_evaluation", nil)
	return status, nil
}

// adoptableOwnerRestart reports an active connection whose owner may be
// read again after its runtime agent restarted. The agent draws a new
// incarnation at every start, so a restart of the owner container (here a
// host overload, 2026-11-07) fails the incarnation pin forever, although the
// container, its private Codex home and the login are unchanged. Only a
// connection with its complete frozen container identity qualifies: the
// runtime then still checks every other part of it.
func adoptableOwnerRestart(m codexConnectionMetadata) bool {
	return m.Phase == connectionActive && m.Incompatibility == nil && m.RuntimeIncarnation != "" &&
		m.ContainerID != "" && m.SessionID != "" && m.OperationID != "" && m.SpecFingerprint != "" && m.Image != ""
}

// openRestartedCodexOwner opens the owner without the incarnation pin: the
// runtime still checks the container (session, role, operation, spec and
// image) and the agent's installation, session and role. It returns the
// bridge of a restarted owner of this connection (nil otherwise), the
// agent's identity, the check's outcome for the log, and the failure: the
// second open's own error, so that it is classified like any owner read
// (an incompatible runtime is recovered, a missing container reported), or
// an identity mismatch when the agent is not a restarted owner.
func (s *Service) openRestartedCodexOwner(ctx context.Context, m codexConnectionMetadata) (appRuntime.AgentBridge, appRuntime.AgentIdentity, string, error) {
	sandbox := codexOwnerIdentity(m)
	sandbox.RuntimeIncarnation = ""
	bridge, err := s.agentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, appRuntime.AgentIdentity{}, "open_without_pin_failed", err
	}
	identity := bridge.Identity()
	check := "restarted"
	switch {
	case identity.SessionID != m.SessionID:
		check = "session_mismatch"
	case identity.Role != appRuntime.RoleLogin:
		check = "role_mismatch"
	case identity.Incarnation == "":
		check = "incarnation_missing"
	case identity.Incarnation == m.RuntimeIncarnation:
		check = "same_incarnation"
	}
	if check != "restarted" {
		_ = bridge.Close()
		return nil, identity, check, appRuntime.ErrSandboxIdentityMismatch
	}
	return bridge, identity, check, nil
}

func utcTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	result := value.UTC()
	return &result
}

func (s *Service) CheckCodexLaunch(ctx context.Context, ownerID string) (decisionErr error) {
	var confirmation CodexConnectionStatus
	defer func() {
		attrs := append(ConnectionLogAttrs(confirmation), slog.String("http_request_id", diagnostics.RequestID(ctx)), slog.String("event", "codex_launch_decision"), slog.String("owner_id", diagnostics.ID(ownerID)), slog.Bool("allowed", decisionErr == nil))
		if decisionErr != nil {
			attrs = append(attrs, diagnostics.ErrorAttrs(decisionErr)...)
			var failure *appRuntime.AgentLaunchError
			if errors.As(decisionErr, &failure) {
				attrs = append(attrs, slog.String("error_code", diagnostics.ID(failure.Code)), slog.String("reason_code", diagnostics.ConnectionReason(failure.Reason)))
			}
		}
		s.logger.LogAttrs(ctx, slog.LevelInfo, "Codex launch decision", attrs...)
	}()
	status, err := s.launchStatus(ctx, ownerID)
	confirmation = status.Codex
	if err != nil {
		return &appRuntime.AgentLaunchError{Kind: agents.Codex, Unavailable: true, Code: "codex_connection_unavailable", Reason: "status_unavailable", RetryAfter: 5 * time.Second}
	}
	switch status.Codex.State {
	case "connected":
		return nil
	case "not_connected", "reconnect_required":
		reason := status.Codex.Reason
		if reason == "" {
			reason = "not_connected"
		}
		return &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_required", Reason: reason}
	default:
		reason := status.Codex.Reason
		if reason == "" {
			reason = "verification_pending"
		}
		return &appRuntime.AgentLaunchError{Kind: agents.Codex, Unavailable: true, Code: "codex_connection_unavailable", Reason: reason, RetryAfter: 5 * time.Second}
	}
}

// ErrTokenRefused is a token that is malformed or that its provider did not
// verify; nothing was written. Any other failure to connect or disconnect
// comes from Pandbox, and the change may have been saved.
var ErrTokenRefused = errors.New("the token was not verified")

// ErrUnknownIntegration names no integration that can be disconnected.
var ErrUnknownIntegration = errors.New("unknown integration")

// WriteCheck says whether the caller may still make its change. It runs right
// before every write, also a repeated one: the check of a token and the wait
// for a lock take time, and a device can be revoked meanwhile. Its error is
// returned as it is and nothing is written after it.
type WriteCheck func(context.Context) error

func mayWrite(ctx context.Context, checks []WriteCheck) error {
	for _, check := range checks {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ConnectGitLab(ctx context.Context, ownerID, token string, checks ...WriteCheck) error {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if err := s.gitlab.ValidateToken(ctx, token); err != nil {
		return fmt.Errorf("%w: GitLab: %w", ErrTokenRefused, err)
	}
	if err := mayWrite(ctx, checks); err != nil {
		return err
	}
	_, err := s.credentials.Put(ctx, ownerID, "gitlab", "default", []byte(strings.TrimSpace(token)))
	return err
}

// SetGitHub enables the GitHub connection.
func (s *Service) SetGitHub(validator GitHubValidator) { s.github = validator }

// ConnectGitHub validates a github.com personal access token and stores it as
// github:default. It returns the accepted token type.
func (s *Service) ConnectGitHub(ctx context.Context, ownerID, token string, checks ...WriteCheck) (github.TokenKind, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if s.github == nil {
		return "", errors.New("GitHub integration is not configured")
	}
	kind, err := s.github.ValidateToken(ctx, token)
	if err != nil {
		return "", fmt.Errorf("%w: GitHub: %w", ErrTokenRefused, err)
	}
	if err := mayWrite(ctx, checks); err != nil {
		return "", err
	}
	if _, err := s.credentials.Put(ctx, ownerID, "github", "default", []byte(strings.TrimSpace(token))); err != nil {
		return "", err
	}
	return kind, nil
}

func (s *Service) Disconnect(ctx context.Context, ownerID, kind string, checks ...WriteCheck) error {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if kind == agents.Claude {
		return s.replaceClaude(ctx, ownerID, "", checks)
	}
	if kind != "gitlab" && kind != "github" && kind != "openai" && !agents.IsAgent(kind) {
		return ErrUnknownIntegration
	}
	// For Codex this comes before the sign-in is canceled, which no write undoes.
	if err := mayWrite(ctx, checks); err != nil {
		return err
	}
	if kind != agents.Codex {
		return s.credentials.Delete(ctx, ownerID, kind+":default")
	}
	s.mu.Lock()
	s.codexGeneration[ownerID]++
	for _, state := range s.flows {
		if state.ownerID == ownerID {
			state.cancelRequested = true
			if state.flow.Status == "starting" || state.flow.Status == "waiting" {
				state.flow.Status = "canceling"
			}
			state.cancel()
		}
	}
	s.mu.Unlock()
	// Serialize the durable transition with login acceptance and checkpoint
	// publication. The lock is released before waiting for the coordinator:
	// cleanup owns subsequent I/O and may need the same commit boundary.
	commitMu := s.ownerCommitLock(ownerID)
	commitMu.Lock()
	for {
		stored, metadataErr := s.connections.load(ctx, ownerID)
		if metadataErr == nil {
			metadata := normalizeCodexConnection(stored.Metadata)
			if metadata.Phase == connectionClosing {
				s.wakeCodexConnectionCoordinator()
				if metadata.ContainerID == "" && metadata.ContainerDispatch == dispatchStarted {
					commitMu.Unlock()
					return nil
				}
				commitMu.Unlock()
				return s.awaitCodexDisconnected(ownerID, metadata.Generation)
			}
			metadata = closingCodexMetadata(metadata, "user_disconnect")
			if metadata.Recovery == nil && metadata.ContainerID == "" && (metadata.ContainerDispatch == dispatchNotStarted || normalizeCodexConnection(stored.Metadata).Phase == connectionFailed) {
				metadata.CloseReason = "confirmed_missing_owner"
			}
			if metadata.CloseOperationID == "" {
				metadata.CloseOperationID = appRuntime.NewRequestID("codex-disconnect")
			}
			if err := mayWrite(ctx, checks); err != nil {
				commitMu.Unlock()
				return err
			}
			_, outcome, replaceErr := s.replaceCodexConnection(ctx, ownerID, stored, metadata)
			if replaceErr != nil {
				commitMu.Unlock()
				return replaceErr
			}
			if outcome == credentials.WriteApplied {
				s.wakeCodexConnectionCoordinator()
				if metadata.ContainerID == "" && metadata.ContainerDispatch == dispatchStarted {
					commitMu.Unlock()
					return nil
				}
				commitMu.Unlock()
				return s.awaitCodexDisconnected(ownerID, metadata.Generation)
			}
			continue
		}
		if !errors.Is(metadataErr, credentials.ErrNotFound) {
			commitMu.Unlock()
			return metadataErr
		}
		break
	}
	// A pre-owner legacy installation can have only codex:default. Snapshot its
	// encrypted version and delete that exact record while retaining the same
	// owner commit lock used by login reservation/commit. Missing connection is
	// not authority to delete a connection that appears later.
	_, legacy, legacyErr := s.credentials.GetRecord(ctx, ownerID, agents.Codex, "default")
	if legacyErr != nil && !errors.Is(legacyErr, credentials.ErrNotFound) {
		commitMu.Unlock()
		return legacyErr
	}
	if legacyErr == nil {
		if err := mayWrite(ctx, checks); err != nil {
			commitMu.Unlock()
			return err
		}
		if _, err := s.credentials.DeleteIfCurrent(ctx, ownerID, legacy); err != nil {
			commitMu.Unlock()
			return err
		}
	}
	commitMu.Unlock()
	return nil
}

var errDisconnectWaitEnded = errors.New("the cleanup of the Codex sign-in takes longer than the wait")

// awaitCodexDisconnected waits for the cleanup of a disconnect whose intent is
// saved. The cleanup goes on when the wait runs out, so that is no failure. An
// ended parent is one, also by its deadline: the coordinator stops with it.
func (s *Service) awaitCodexDisconnected(ownerID, generation string) error {
	waitCtx, cancel := context.WithTimeoutCause(s.mutationCtx, s.disconnectTimeout, errDisconnectWaitEnded)
	defer cancel()
	unfinished := func() bool {
		if !errors.Is(context.Cause(waitCtx), errDisconnectWaitEnded) {
			return false
		}
		s.connectionObservation(waitCtx, ownerID+":disconnect", "codex_disconnect_wait", generation, []slog.Attr{slog.String("owner_id", diagnostics.ID(ownerID)),
			slog.String("connection_generation", diagnostics.ID(generation)), slog.String("stage", "cleanup"), slog.String("outcome", "unfinished")}, waitCtx.Err())
		return true
	}
	// Observation cannot outlive the coordinator that can complete cleanup.
	// The durable Closing intent remains for the next service incarnation.
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		stored, err := s.connections.load(waitCtx, ownerID)
		if errors.Is(err, credentials.ErrNotFound) || errors.Is(err, context.DeadlineExceeded) && unfinished() {
			return nil
		}
		if err != nil {
			return err
		}
		if normalizeCodexConnection(stored.Metadata).Generation != generation || stored.Metadata.Phase == connectionClosed {
			return nil
		}
		select {
		case <-waitCtx.Done():
			if unfinished() {
				return nil
			}
			return waitCtx.Err()
		case <-ticker.C:
			s.wakeCodexConnectionCoordinator()
		}
	}
}

func (s *Service) ownerCommitLock(ownerID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock := s.ownerCommitMu[ownerID]
	if lock == nil {
		lock = &sync.Mutex{}
		if s.ownerCommitMu == nil {
			s.ownerCommitMu = map[string]*sync.Mutex{}
		}
		s.ownerCommitMu[ownerID] = lock
	}
	return lock
}

func (s *Service) StartCodexLogin(ownerID string, ownerVersion int64) (LoginFlow, error) {
	if ownerVersion <= 0 {
		return LoginFlow{}, errors.New("owner browser session is invalid")
	}
	id, err := randomID()
	if err != nil {
		return LoginFlow{}, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	sandboxID := "login-" + id
	state := &flowState{ownerID: ownerID, ownerVersion: ownerVersion, authGeneration: id, sandboxID: sandboxID, cancel: cancel, flow: LoginFlow{ID: id, Status: "starting", Stage: "preparing_runtime", CreatedAt: time.Now().UTC()}}
	s.mu.Lock()
	state.generation = s.codexGeneration[ownerID]
	s.pruneFlowsLocked(time.Now().UTC())
	if s.stopping {
		s.mu.Unlock()
		cancel()
		closeCtx, closeCancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
		if current, loadErr := s.connections.load(closeCtx, ownerID); loadErr == nil && current.Metadata.Generation == id {
			next := normalizeCodexConnection(current.Metadata)
			next.Phase, next.Step, next.Closing = connectionClosing, stepCleanupInstaller, true
			next.CloseReason = "service_stopping"
			next.CloseOperationID = appRuntime.NewRequestID("codex-disconnect")
			_, _, _ = s.replaceCodexConnection(closeCtx, ownerID, current, next)
		}
		closeCancel()
		s.wakeCodexConnectionCoordinator()
		return LoginFlow{}, errors.New("integration service is stopping")
	}
	for _, existing := range s.flows {
		if existing.ownerID == ownerID && (existing.flow.Status == "starting" || existing.flow.Status == "waiting" || existing.flow.Status == "canceling" || existing.flow.Status == "cleanup_pending") {
			s.mu.Unlock()
			cancel()
			return LoginFlow{}, errors.New("a Codex login is already running")
		}
	}
	s.mu.Unlock()
	metadata := codexConnectionMetadata{
		SchemaVersion: codexConnectionSchemaVersion, Revision: 1,
		ManagerGeneration: s.managerGeneration,
		Phase:             connectionProvisioning, Step: stepResolveSpec,
		OperationID: appRuntime.NewRequestID("codex-owner-provision"),
		Generation:  id, SessionID: sandboxID, Acceptance: codexAcceptancePending,
		ContainerDispatch: dispatchNotStarted,
		OwnerVersion:      ownerVersion, CreatedAt: state.flow.CreatedAt,
		LoginDeadline: state.flow.CreatedAt.Add(15 * time.Minute),
	}
	// Serialize the initial durable insert with coordinator adoption. Without
	// this short boundary, startup recovery can observe the new record before
	// this command publishes its local executor and start a second worker for
	// the same generation.
	commitMu := s.ownerCommitLock(ownerID)
	commitMu.Lock()
	stored, outcome, err := s.connections.create(ctx, ownerID, metadata)
	if err != nil {
		commitMu.Unlock()
		cancel()
		return LoginFlow{}, fmt.Errorf("reserve Codex auth owner: %w", err)
	}
	if outcome != credentials.WriteApplied {
		commitMu.Unlock()
		cancel()
		return LoginFlow{}, errors.New("a Codex connection already exists")
	}
	state.connection = &stored.Record
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		commitMu.Unlock()
		cancel()
		return LoginFlow{}, errors.New("integration service is stopping")
	}
	s.flows[id] = state
	s.wg.Add(1)
	s.mu.Unlock()
	commitMu.Unlock()
	flow := state.flow
	go func() {
		defer s.wg.Done()
		s.runCodexLogin(ctx, state)
	}()
	return flow, nil
}

func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	s.cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.wg.Wait() }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) LoginFlow(ownerID, id string) (LoginFlow, error) {
	s.mu.Lock()
	s.pruneFlowsLocked(time.Now().UTC())
	state, ok := s.flows[id]
	if ok && state.ownerID == ownerID {
		flow := state.flow
		s.mu.Unlock()
		return s.withLoginTerminal(ownerID, flow), nil
	}
	s.mu.Unlock()
	stored, err := s.connections.load(s.ctx, ownerID)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return LoginFlow{}, ErrLoginFlowNotFound
		}
		return LoginFlow{}, err
	}
	metadata := normalizeCodexConnection(stored.Metadata)
	if metadata.Generation != id {
		return LoginFlow{}, ErrLoginFlowNotFound
	}
	return s.withLoginTerminal(ownerID, codexLoginFlowReadModel(metadata)), nil
}

func (s *Service) CurrentLoginFlow(ownerID string) (LoginFlow, error) {
	if flow, ok := s.runningLoginFlow(ownerID); ok {
		return s.withLoginTerminal(ownerID, flow), nil
	}
	stored, err := s.connections.load(s.ctx, ownerID)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return LoginFlow{}, ErrLoginFlowNotFound
		}
		return LoginFlow{}, err
	}
	return s.withLoginTerminal(ownerID, codexLoginFlowReadModel(normalizeCodexConnection(stored.Metadata))), nil
}

// SignInRunning reports whether a Codex sign-in waits to be finished or
// cleaned up. It does not read the sign-in's terminal.
func (s *Service) SignInRunning(ctx context.Context, ownerID string) (bool, error) {
	if _, ok := s.runningLoginFlow(ownerID); ok {
		return true, nil
	}
	stored, err := s.connections.load(ctx, ownerID)
	if errors.Is(err, credentials.ErrNotFound) {
		return false, nil
	}
	return err == nil && signingIn(normalizeCodexConnection(stored.Metadata)), err
}

// signingIn tells the cleanup of a canceled sign-in from the disconnect of a
// connection that worked: the saved flow is canceling in both.
func signingIn(metadata codexConnectionMetadata) bool {
	phase := metadata.Phase
	if phase == connectionClosing {
		phase = metadata.CloseFromPhase
	}
	switch phase {
	case connectionProvisioning, connectionAuthorizing, connectionVerifying:
		return true
	default:
		return false
	}
}

func (f LoginFlow) running() bool {
	switch f.Status {
	case "starting", "waiting", "canceling", "cleanup_pending":
		return true
	default:
		return false
	}
}

func (s *Service) runningLoginFlow(ownerID string) (LoginFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneFlowsLocked(time.Now().UTC())
	for _, state := range s.flows {
		if state.ownerID == ownerID && state.flow.running() {
			return state.flow, true
		}
	}
	return LoginFlow{}, false
}

func (s *Service) withLoginTerminal(ownerID string, flow LoginFlow) LoginFlow {
	if s.loginTerminals == nil || flow.TerminalID == "" || flow.Status == "connected" || flow.Status == "canceled" {
		return flow
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	record, err := s.loginTerminals.Get(ctx, ownerID, flow.TerminalID)
	if err == nil && record.EffectivePurpose() == terminal.PurposeCodexLogin && record.TargetGeneration == flow.ID {
		flow.Terminal = &record
	}
	return flow
}

func codexLoginFlowReadModel(metadata codexConnectionMetadata) LoginFlow {
	flow := LoginFlow{ID: metadata.Generation, CreatedAt: metadata.CreatedAt}
	if metadata.LoginTransport == codexLoginTransportTerminalV1 {
		flow.TerminalID = metadata.LoginExecutionID
	}
	if flow.CreatedAt.IsZero() {
		flow.CreatedAt = time.Now().UTC()
	}
	switch metadata.Phase {
	case connectionProvisioning:
		flow.Status, flow.Stage = "starting", "preparing_runtime"
	case connectionAuthorizing:
		flow.Status, flow.Stage = "waiting", "device_login"
	case connectionVerifying:
		flow.Status, flow.Stage = "waiting", "checking_connection"
	case connectionActive:
		flow.Status, flow.Stage = "connected", "checking_connection"
	case connectionClosing:
		flow.Status, flow.Stage = "canceling", "finishing_cleanup"
	case connectionClosed:
		flow.Status = "canceled"
	case connectionFailed:
		flow.Status, flow.Stage, flow.Reason = "failed", "preparing_runtime", metadata.Retry.Reason
	default:
		flow.Status, flow.Reason = "failed", "connection_metadata_invalid"
	}
	flow.RestartRequired = (metadata.Phase == connectionAuthorizing || metadata.Phase == connectionVerifying) && metadata.LoginTransport != codexLoginTransportTerminalV1
	return flow
}

func (s *Service) pruneFlowsLocked(now time.Time) {
	for id, state := range s.flows {
		terminal := state.flow.Status == "connected" || state.flow.Status == "failed" || state.flow.Status == "canceled"
		if terminal && !state.completedAt.IsZero() && now.Sub(state.completedAt) > time.Hour {
			delete(s.flows, id)
		}
	}
}

func (s *Service) CancelLogin(ownerID, id string) error {
	// Serialize the cancellation decision with credential persistence. A
	// cancellation cannot be accepted while the successful result is being
	// committed, and an accepted cancellation can never be followed by Put.
	commitMu := s.ownerCommitLock(ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	// flow and every field below it are protected by s.mu. Re-read the map and
	// classify the mutable status only after taking the owner commit lock; this
	// preserves the shared lock order ownerCommitLock -> s.mu and releases the
	// global mutex before any repository I/O.
	s.mu.Lock()
	state, ok := s.flows[id]
	if ok && state.ownerID != ownerID {
		ok = false
	}
	failed := ok && state.flow.Status == "failed"
	terminal := ok && (state.flow.Status == "cleanup_pending" || state.flow.Status == "connected" || state.flow.Status == "canceled")
	s.mu.Unlock()
	if !ok || failed {
		return s.cancelDurableFailedCodexLoginLocked(ownerID, id, state)
	}
	if terminal {
		return nil
	}
	// The foreground finalizer may have committed acceptance while losing both
	// the write response and its first read-back. Local flow state is therefore
	// not authoritative enough to accept a destructive cancellation. Resolve
	// the exact durable generation while holding the same owner lock used by
	// acceptance and Closing transitions.
	if state.connection != nil {
		ctx, cancelAcceptanceRead := context.WithTimeout(s.mutationCtx, 10*time.Second)
		acceptance := s.observeCodexAcceptanceLocked(ctx, state)
		cancelAcceptanceRead()
		switch acceptance {
		case acceptedLoginConnected:
			return nil
		case acceptedLoginPending:
			return errors.New("codex login acceptance is temporarily unavailable")
		}
	}
	// Once the owner reservation exists, accepting cancellation first makes the
	// exact generation durable as Closing. ContainerCreate may already have
	// committed externally even when its caller has not received a response.
	// Keeping this intent lets Status or a replacement backend discover and
	// remove that exact login owner without authorizing deletion of a newer one.
	for {
		if _, _, err := s.persistFlowClosingLocked(state, state.containerID); err != nil {
			if errors.Is(err, errCodexLifecycleChanged) {
				continue
			}
			return fmt.Errorf("persist canceled Codex login cleanup: %w", err)
		}
		break
	}
	s.mu.Lock()
	state.cancelRequested = true
	if state.flow.Status == "starting" || state.flow.Status == "waiting" {
		state.flow.Status = "canceling"
	}
	cancel := state.cancel
	s.mu.Unlock()
	cancel()
	s.wakeCodexConnectionCoordinator()
	return nil
}

// cancelDurableFailedCodexLoginLocked adopts an exact failed generation after
// a backend restart and hands its cleanup to the lifecycle coordinator. A
// failed read model is not proof that its durable reservation or external
// resources have been removed. The generation CAS below prevents a late retry
// from closing a newer accepted connection.
//
// The caller holds ownerCommitLock(ownerID). Runtime I/O remains exclusively in
// the coordinator; this command only commits the close intent and publishes a
// local waiter so the exact-flow endpoint can report confirmed completion.
func (s *Service) cancelDurableFailedCodexLoginLocked(ownerID, id string, existing *flowState) error {
	ctx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
	defer cancel()
	for {
		stored, err := s.connections.load(ctx, ownerID)
		if err != nil {
			if errors.Is(err, credentials.ErrNotFound) && existing != nil {
				s.mu.Lock()
				if current := s.flows[id]; current == existing && current.ownerID == ownerID {
					current.flow.Status = "canceled"
					current.completedAt = time.Now().UTC()
				}
				s.mu.Unlock()
				return nil
			}
			if errors.Is(err, credentials.ErrNotFound) {
				return ErrLoginFlowNotFound
			}
			return err
		}
		metadata := normalizeCodexConnection(stored.Metadata)
		if metadata.Generation != id {
			return ErrLoginFlowNotFound
		}
		switch {
		case metadata.Phase == connectionActive || metadata.Acceptance == codexAcceptanceAccepted:
			return nil
		case metadata.Phase == connectionClosing:
			s.ensureCanceledCodexFlowWaiterLocked(ownerID, stored, existing)
			s.wakeCodexConnectionCoordinator()
			return nil
		case metadata.Phase != connectionFailed:
			return ErrLoginFlowNotFound
		}

		next := metadata
		next.CloseFromPhase, next.CloseFromStep = metadata.Phase, metadata.Step
		next.Phase, next.Step, next.Closing = connectionClosing, stepCleanupInstaller, true
		next.CloseReason = "user_cancel_failed_login"
		if next.ContainerID == "" {
			next.CloseReason = "confirmed_missing_owner"
		}
		if next.CloseOperationID == "" {
			next.CloseOperationID = appRuntime.NewRequestID("codex-cancel-failed-login")
		}
		updated, outcome, replaceErr := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if replaceErr != nil {
			return replaceErr
		}
		if outcome != credentials.WriteApplied {
			continue
		}
		s.ensureCanceledCodexFlowWaiterLocked(ownerID, updated, existing)
		s.wakeCodexConnectionCoordinator()
		return nil
	}
}

// ensureCanceledCodexFlowWaiterLocked publishes only the read-model waiter for
// coordinator-owned cleanup. It does not start another provisioning executor.
// The caller holds the owner commit lock, which serializes this publication
// with replacement acceptance and creation.
func (s *Service) ensureCanceledCodexFlowWaiterLocked(ownerID string, stored storedCodexConnection, existing *flowState) {
	metadata := normalizeCodexConnection(stored.Metadata)
	s.mu.Lock()
	defer s.mu.Unlock()
	state := existing
	if state == nil {
		if current, ok := s.flows[metadata.Generation]; ok && current.ownerID == ownerID {
			state = current
		} else {
			_, cancel := context.WithCancel(s.ctx)
			state = &flowState{
				ownerID: ownerID, ownerVersion: metadata.OwnerVersion,
				authGeneration: metadata.Generation, sandboxID: metadata.SessionID,
				containerID: metadata.ContainerID, cancel: cancel,
			}
			s.flows[metadata.Generation] = state
		}
	}
	state.connection = &stored.Record
	state.cancelRequested = true
	state.flow = codexLoginFlowReadModel(metadata)
}

func (s *Service) runCodexLogin(ctx context.Context, state *flowState) {
	ctx = diagnostics.WithOwnerID(ctx, state.ownerID)
	defer state.cancel()
	stopVersionWatch := make(chan struct{})
	var stopVersionWatchOnce sync.Once
	stopVersionWatcher := func() { stopVersionWatchOnce.Do(func() { close(stopVersionWatch) }) }
	defer stopVersionWatcher()
	go s.cancelWhenOwnerSessionChanges(ctx, state, stopVersionWatch)
	sandbox, identity, err := s.provisionCodexOwner(ctx, state)
	if err != nil {
		if ctx.Err() != nil && !s.cancellationRequested(state) {
			return
		}
		if s.flowCanceled(ctx, state) {
			if errors.Is(err, errCodexOwnerCreateRejected) {
				closeCtx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
				if stored, loadErr := s.connections.load(closeCtx, state.ownerID); loadErr == nil {
					next := normalizeCodexConnection(stored.Metadata)
					if next.Generation == state.authGeneration && next.Phase == connectionClosing {
						next.CloseReason = "confirmed_missing_owner"
						_, _, _ = s.replaceCodexConnection(closeCtx, state.ownerID, stored, next)
					}
				}
				cancel()
			}
			s.wakeCodexConnectionCoordinator()
			s.setCleanupPending(state)
		} else {
			s.closeFlowConnection(state, state.containerID)
			switch {
			case appRuntime.ProvisioningReason(err) == codexSignInUnsupported:
				s.setReason(state, codexSignInUnsupported)
				s.finish(state, "failed", "The selected Codex version does not support sign-in")
			case errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired):
				s.setReason(state, "runtime_upgrade_required")
				s.finish(state, "failed", "Codex sign-in requires a newer runtime image")
			default:
				s.setReason(state, "runtime_preparation_failed")
				s.finish(state, "failed", "Could not prepare the Codex login environment")
			}
		}
		return
	}
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	state.containerID = sandbox.ContainerID
	commitMu.Unlock()
	sandboxID := state.sandboxID
	complete := func(status, message string) {
		// A concurrent Status recovery or an acceptance write with a lost
		// response may already have committed this generation. Resolve that
		// durable result before granting the old browser flow any destructive
		// cleanup authority.
		for {
			adoptCtx, adoptCancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
			outcome := s.adoptDurableCodexAcceptance(adoptCtx, state)
			adoptCancel()
			switch outcome {
			case acceptedLoginConnected:
				return
			case acceptedLoginPending:
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(codexLoginFinalizeRetry):
					continue
				}
			}
			break
		}
		s.closeFlowConnection(state, sandbox.ContainerID)
		if s.cancellationRequested(state) {
			status = "canceled"
			message = ""
		}
		s.finish(state, status, message)
	}
	s.setStatus(state, "waiting")
	ownerEnvironment := []string{"CODEX_HOME=" + identity.CodexAuthOwner.PrivateHome}
	connection, loadErr := s.connections.load(ctx, state.ownerID)
	if loadErr != nil {
		s.finish(state, "failed", "Could not resume the Codex login operation")
		return
	}
	connection.Metadata = normalizeCodexConnection(connection.Metadata)
	if connection.Metadata.Phase == connectionAuthorizing {
		s.setStage(state, "device_login")
		var result appRuntime.RunResult
		loginCtx := ctx
		loginCancel := func() {}
		if !connection.Metadata.LoginDeadline.IsZero() {
			loginCtx, loginCancel = context.WithDeadline(ctx, connection.Metadata.LoginDeadline)
		}
		if s.loginTerminals != nil && connection.Metadata.LoginTransport == codexLoginTransportTerminalV1 {
			target, targetErr := s.ResolveLoginTerminalTarget(loginCtx, state.ownerID, state.authGeneration)
			if targetErr != nil {
				err = targetErr
			} else {
				argv := appRuntime.CodexAuthArgv("login", "--device-auth")
				environment := ownerEnvironment
				if fixture, ok := s.loginBoundary.(codexLoginTerminalFixture); ok {
					argv, environment, err = fixture.PrepareLoginTerminal(loginCtx, s.agentRuntime, sandbox, identity.CodexAuthOwner.PrivateHome)
				}
				request := terminal.OpenRequest{
					ID: connection.Metadata.LoginExecutionID, OwnerID: state.ownerID, SessionID: sandbox.SessionID,
					OperationID: connection.Metadata.LoginExecutionID, Purpose: terminal.PurposeCodexLogin,
					TargetGeneration: state.authGeneration, Title: "Connect Codex",
					Argv: argv, WorkingDir: "/home/sandbox", Environment: environment, Columns: 120, Rows: 32,
				}
				if err == nil {
					fingerprint, fingerprintErr := terminal.CommandFingerprint(request)
					if fingerprintErr != nil {
						s.finish(state, "failed", "Could not prepare the Codex login command")
						loginCancel()
						return
					}
					if connection.Metadata.LoginFingerprint != fingerprint {
						stored, transitionErr := s.transitionCodexConnection(loginCtx, state, connectionAuthorizing, stepEnsureDeviceLogin, func(next *codexConnectionMetadata) {
							next.LoginFingerprint = fingerprint
						})
						if transitionErr != nil {
							loginCancel()
							if !errors.Is(transitionErr, errCodexLifecycleChanged) {
								s.logger.Warn("persist Codex login terminal fingerprint", "error", transitionErr, "generation", state.authGeneration)
							}
							return
						}
						connection = stored
					}
				}
				var record terminal.Record
				var ensureErr error
				if err == nil {
					record, ensureErr = s.loginTerminals.EnsureCommand(loginCtx, request, target)
				}
				if ensureErr != nil {
					err = ensureErr
				} else {
					s.mu.Lock()
					state.flow.TerminalID = record.ID
					state.flow.Terminal = &record
					s.mu.Unlock()
					s.notifyWorkspace(state.ownerID)
					result, err = s.loginTerminals.ObserveCommand(loginCtx, state.ownerID, record.ID, state.authGeneration)
				}
			}
		} else if durableBoundary, ok := s.loginBoundary.(durableCodexLoginBoundary); ok {
			writer := flowWriter{service: s, state: state}
			result, err = durableBoundary.DeviceLoginIdentified(loginCtx, s.agentRuntime, sandbox, identity.CodexAuthOwner.PrivateHome, connection.Metadata.LoginExecutionID, connection.Metadata.LoginFingerprint, writer, writer)
		} else {
			writer := flowWriter{service: s, state: state}
			result, err = s.loginBoundary.DeviceLogin(loginCtx, s.runtime, s.agentRuntime, sandbox, identity.CodexAuthOwner.PrivateHome, writer, writer)
		}
		loginCancel()
		if err != nil || result.ExitCode != 0 {
			s.logger.Warn("Codex device login did not complete", "error", err, "exit_code", result.ExitCode, "generation", state.authGeneration)
			if errors.Is(loginCtx.Err(), context.DeadlineExceeded) {
				if s.loginTerminals != nil && connection.Metadata.LoginTransport == codexLoginTransportTerminalV1 {
					cancelCtx, cancelTerminal := context.WithTimeout(s.mutationCtx, 10*time.Second)
					_ = s.loginTerminals.TerminateCommand(cancelCtx, state.ownerID, connection.Metadata.LoginExecutionID, state.authGeneration, appRuntime.NewRequestID("codex-login-timeout"))
					cancelTerminal()
				} else {
					appRuntime.CancelManagedExecution(s.agentRuntime, sandbox, connection.Metadata.LoginExecutionID)
				}
				complete("failed", "Codex login timed out")
				return
			}
			if ctx.Err() != nil && !s.cancellationRequested(state) {
				return
			}
			if ctx.Err() != nil {
				complete("canceled", "")
			} else {
				complete("failed", "Codex login did not complete")
			}
			return
		}
		if _, transitionErr := s.transitionCodexConnection(ctx, state, connectionAuthorizing, stepEnsureDeviceLogin, func(next *codexConnectionMetadata) {
			next.Phase, next.Step = connectionVerifying, stepVerifyAndAccept
		}); transitionErr != nil {
			if errors.Is(transitionErr, errCodexLifecycleChanged) && s.flowCanceled(ctx, state) {
				s.wakeCodexConnectionCoordinator()
				s.setCleanupPending(state)
				return
			}
			s.finish(state, "failed", "Could not persist Codex login completion")
			return
		}
	} else if connection.Metadata.Phase != connectionVerifying {
		return
	}
	if ctx.Err() != nil {
		if s.cancellationRequested(state) {
			complete("canceled", "")
		}
		return
	}
	s.setStage(state, "checking_connection")
	// DeviceLogin is the acceptance boundary for the sole refresh credential.
	// Every later stage has one owner and one decision table: confirmed
	// revocation/rejection cleans up, while transport, runtime and storage
	// ambiguity retains the owner and retries without a second device login.
	waitForRetry := func() bool {
		if s.waitAcceptedLoginRetry(ctx) {
			return true
		}
		if s.cancellationRequested(state) {
			complete("canceled", "")
		}
		return false
	}
	for {
		switch s.acceptedLoginAuthority(ctx, state) {
		case acceptedLoginRevoked, acceptedLoginCanceled:
			complete("canceled", "")
			return
		case acceptedLoginPending:
			if !waitForRetry() {
				return
			}
			continue
		}

		// This CLI observation is diagnostic only. A transport error, deadline
		// result or generic non-zero exit is not proof that credentials were
		// rejected; the protected auth-owner check below is authoritative.
		_, _ = s.loginBoundary.VerifyLogin(ctx, s.runtime, s.agentRuntime, sandbox, identity.CodexAuthOwner.PrivateHome)
		if s.cancellationRequested(state) {
			complete("canceled", "")
			return
		}

		verificationCtx, verificationCancel := context.WithTimeout(ctx, 20*time.Second)
		verifiedStatus := s.requestCodexOwnerStatus(verificationCtx, codexConnectionMetadata{
			Generation: state.authGeneration, SessionID: sandboxID, ContainerID: sandbox.ContainerID,
		}, true)
		verificationCancel()
		if verifiedStatus.State == "reconnect_required" {
			complete("failed", "Codex authorization was rejected during verification")
			return
		}
		if verifiedStatus.Reason == "owner_status_unsupported" || verifiedStatus.Reason == "owner_generation_mismatch" || verifiedStatus.Reason == "owner_missing" {
			complete("failed", "Codex authorization owner could not publish credentials")
			return
		}
		if verifiedStatus.State != "connected" {
			if !waitForRetry() {
				return
			}
			continue
		}
		state.verifiedHealth = &verifiedStatus
		break
	}

	// Durable acceptance is the lifecycle boundary. The optional encrypted
	// disaster-recovery checkpoint must never keep a verified connection in a
	// pre-acceptance phase or give a late browser callback cleanup authority.
	for {
		switch s.finishAcceptedLogin(ctx, state) {
		case acceptedLoginConnected:
			stopVersionWatcher()
		case acceptedLoginRevoked, acceptedLoginCanceled:
			complete("canceled", "")
			return
		case acceptedLoginPending:
			if !waitForRetry() {
				return
			}
			continue
		}
		break
	}

	// account/read may have rotated the private file. Read the latest owner state
	// once successfully, then retain that immutable candidate while Mongo commit
	// is retried. A database outage must not restart earlier external stages.
	var checkpoint []byte
	flowFinalized := true
	for {
		if !flowFinalized {
			switch s.acceptedLoginAuthority(ctx, state) {
			case acceptedLoginRevoked, acceptedLoginCanceled:
				complete("canceled", "")
				return
			case acceptedLoginPending:
				if !waitForRetry() {
					return
				}
				continue
			}
		}
		authFile, checkpointErr := appRuntime.RunManaged(ctx, s.agentRuntime, sandbox, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"cat", identity.CodexAuthOwner.AuthFile}, WorkingDir: "/home/sandbox", Environment: ownerEnvironment, Timeout: 10 * time.Second})
		if checkpointErr != nil || authFile.ExitCode != 0 {
			// A runtime-enforced deadline is an explicit infrastructure outcome,
			// not credential rejection. Protected verification and browser
			// authority are already confirmed, so the optional disaster-recovery
			// checkpoint must not keep the accepted login modal open forever.
			if authFile.Reason == "deadline_exceeded" && !flowFinalized {
				switch s.finishAcceptedLogin(ctx, state) {
				case acceptedLoginConnected:
					flowFinalized = true
					stopVersionWatcher()
				case acceptedLoginRevoked, acceptedLoginCanceled:
					complete("canceled", "")
					return
				}
			}
			if !waitForRetry() {
				return
			}
			continue
		}
		checkpoint = append([]byte(nil), authFile.Stdout...)
		if flowFinalized {
			switch s.persistConnectedCodexCheckpoint(ctx, state, checkpoint) {
			case acceptedLoginConnected:
				return
			case acceptedLoginCanceled, acceptedLoginRevoked:
				return
			case acceptedLoginPending:
				if !waitForRetry() {
					return
				}
				continue
			}
		}
		break
	}
	_ = checkpoint
}

// persistFlowClosingLocked transitions this flow's current durable reservation
// to the shared disconnect protocol. The caller owns ownerCommitLock.
func (s *Service) persistFlowClosingLocked(state *flowState, containerID string) (codexConnectionMetadata, bool, error) {
	ctx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
	defer cancel()
	stored, err := s.connections.load(ctx, state.ownerID)
	if errors.Is(err, credentials.ErrNotFound) {
		return codexConnectionMetadata{}, false, nil
	}
	if err != nil {
		return codexConnectionMetadata{}, false, err
	}
	current := normalizeCodexConnection(stored.Metadata)
	if current.Generation != state.authGeneration || !s.ownsCodexManagerGeneration(current) || current.SessionID != "login-"+state.flow.ID {
		return current, false, nil
	}
	// Cancel only owns a pending login. Once this exact generation has crossed
	// durable acceptance, its lifecycle belongs to Disconnect; no stale login
	// cleanup path may rewrite it as Closing.
	if current.Acceptance == codexAcceptanceAccepted || current.Phase == connectionActive || current.Phase == connectionRecovering {
		state.connection = &stored.Record
		s.adoptConnectedFlow(state)
		return current, false, nil
	}
	if containerID != "" {
		current.ContainerID = containerID
	}
	current.CloseFromPhase, current.CloseFromStep = current.Phase, current.Step
	current.Closing = true // retained only for old readers during rollout
	current.Phase = connectionClosing
	current.Step = stepCleanupInstaller
	current.CloseReason = "login_canceled"
	if current.ContainerID == "" && current.ContainerDispatch == dispatchNotStarted {
		current.CloseReason = "confirmed_missing_owner"
	}
	if current.CloseOperationID == "" {
		current.CloseOperationID = appRuntime.NewRequestID("codex-disconnect")
	}
	next, outcome, err := s.replaceCodexConnection(ctx, state.ownerID, stored, current)
	if err != nil {
		return codexConnectionMetadata{}, false, err
	}
	if outcome != credentials.WriteApplied {
		return current, false, errCodexLifecycleChanged
	}
	state.connection = &next.Record
	return current, true, nil
}

// closeFlowConnection is used only after ContainerCreate has resolved. It
// never removes the reservation merely because a Delete attempt failed.
func (s *Service) closeFlowConnection(state *flowState, containerID string) {
	s.setCleanupPending(state)
	for {
		commitMu := s.ownerCommitLock(state.ownerID)
		commitMu.Lock()
		_, owned, err := s.persistFlowClosingLocked(state, containerID)
		commitMu.Unlock()
		if err == nil {
			if owned {
				s.wakeCodexConnectionCoordinator()
				_ = s.awaitCodexDisconnected(state.ownerID, state.authGeneration)
			}
			return
		}
		s.logger.Error("persist Codex login cleanup", "error", err, "generation", state.authGeneration)
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Service) acceptedLoginAuthority(ctx context.Context, state *flowState) acceptedLoginOutcome {
	if outcome := s.adoptDurableCodexAcceptance(ctx, state); outcome != acceptedLoginAuthorized {
		return outcome
	}
	if s.cancellationRequested(state) {
		return acceptedLoginCanceled
	}
	version, err := s.owners.SessionVersion(ctx, state.ownerID)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidSession) {
			return acceptedLoginRevoked
		}
		return acceptedLoginPending
	}
	if version != state.ownerVersion {
		return acceptedLoginRevoked
	}
	return acceptedLoginAuthorized
}

// commitCodexConnectionAcceptanceLocked is the sole durable linearization
// point for an accepted login. The caller owns ownerCommitLock. Once this
// transition commits, later checkpoint work belongs to the persistent
// connection and must not consult or revoke the initiating browser session.
func (s *Service) commitCodexConnectionAcceptanceLocked(ctx context.Context, ownerID string, ownerVersion int64, generation, sessionID string, state *flowState) acceptedLoginOutcome {
	liveState := state != nil
	if state == nil {
		state = &flowState{ownerID: ownerID, ownerVersion: ownerVersion, authGeneration: generation, sandboxID: sessionID}
	}
	outcome := s.observeCodexAcceptanceLocked(ctx, state)
	if outcome != acceptedLoginAuthorized {
		return outcome
	}
	if liveState && s.cancellationRequested(state) {
		return acceptedLoginCanceled
	}
	if state.ownerVersion != ownerVersion {
		return acceptedLoginCanceled
	}
	// Recheck immediately before the durable write. This defines the authority
	// observation at which the persistent connection is accepted.
	version, err := s.owners.SessionVersion(ctx, ownerID)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidSession) {
			return acceptedLoginRevoked
		}
		return acceptedLoginPending
	}
	if version != ownerVersion {
		return acceptedLoginRevoked
	}
	stored, err := s.connections.load(ctx, ownerID)
	if err != nil {
		return acceptedLoginPending
	}
	current := normalizeCodexConnection(stored.Metadata)
	if current.Generation != generation || !s.ownsCodexManagerGeneration(current) || current.SessionID != sessionID || current.Phase == connectionClosing || current.Acceptance != codexAcceptancePending || current.OwnerVersion != ownerVersion {
		return acceptanceCommitOutcome(s.observeCodexAcceptanceLocked(ctx, state))
	}
	current.Acceptance = codexAcceptanceAccepted
	now := time.Now().UTC()
	current.AcceptedAt = &now
	current.Phase, current.Step = connectionActive, stepVerifyAndAccept
	if state.verifiedHealth != nil {
		current.Health = &codexConnectionHealth{Status: *state.verifiedHealth}
	}
	next, writeOutcome, err := s.replaceCodexConnection(ctx, ownerID, stored, current)
	if err != nil {
		// CAS may have committed and only lost its response. The durable
		// generation decides whether acceptance happened.
		return acceptanceCommitOutcome(s.observeCodexAcceptanceLocked(ctx, state))
	}
	if writeOutcome != credentials.WriteApplied {
		return acceptanceCommitOutcome(s.observeCodexAcceptanceLocked(ctx, state))
	}
	if state != nil {
		state.connection = &next.Record
		s.adoptConnectedFlow(state)
	}
	return acceptedLoginConnected
}

// acceptanceCommitOutcome converts the internal observation that a generation
// is still authorized-but-pending into the public result of a failed commit.
// Callers must retry that result through the bounded backoff path rather than
// immediately re-entering the write loop.
func acceptanceCommitOutcome(outcome acceptedLoginOutcome) acceptedLoginOutcome {
	if outcome == acceptedLoginAuthorized {
		return acceptedLoginPending
	}
	return outcome
}

// observeCodexAcceptanceLocked resolves the durable phase for an exact live
// flow. The caller owns ownerCommitLock. acceptedLoginAuthorized means the
// generation is conclusively still pending; acceptedLoginPending means the
// durable result is unknown and destructive work is forbidden.
func (s *Service) observeCodexAcceptanceLocked(ctx context.Context, state *flowState) acceptedLoginOutcome {
	stored, err := s.connections.load(ctx, state.ownerID)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return acceptedLoginCanceled
		}
		return acceptedLoginPending
	}
	current := normalizeCodexConnection(stored.Metadata)
	if current.Generation != state.authGeneration || !s.ownsCodexManagerGeneration(current) || current.SessionID != state.sandboxID || current.Phase == connectionClosing {
		return acceptedLoginCanceled
	}
	if current.Acceptance == codexAcceptancePending {
		if current.OwnerVersion != state.ownerVersion {
			return acceptedLoginCanceled
		}
		return acceptedLoginAuthorized
	}
	state.connection = &stored.Record
	s.adoptConnectedFlow(state)
	return acceptedLoginConnected
}

func (s *Service) adoptDurableCodexAcceptance(ctx context.Context, state *flowState) acceptedLoginOutcome {
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	return s.observeCodexAcceptanceLocked(ctx, state)
}

func (s *Service) flowForCodexConnection(ownerID string, metadata codexConnectionMetadata) *flowState {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, state := range s.flows {
		if state.ownerID == ownerID && state.authGeneration == metadata.Generation && state.sandboxID == metadata.SessionID {
			return state
		}
	}
	return nil
}

func (s *Service) adoptConnectedFlow(state *flowState) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	state.authorityRevoked = false
	state.flow.Status = "connected"
	state.flow.Error = ""
	if state.completedAt.IsZero() {
		state.completedAt = time.Now().UTC()
	}
}

func (s *Service) waitAcceptedLoginRetry(ctx context.Context) bool {
	timer := time.NewTimer(codexLoginFinalizeRetry)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Service) commitAcceptedCodexCredential(ctx context.Context, state *flowState, content []byte) acceptedLoginOutcome {
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	switch outcome := s.observeCodexAcceptanceLocked(ctx, state); outcome {
	case acceptedLoginConnected:
		// Acceptance may have been committed by Status recovery. This write is
		// now only the optional disaster-recovery checkpoint and has no authority
		// over the persistent connection lifecycle.
		if _, err := s.credentials.Put(ctx, state.ownerID, agents.Codex, "default", content); err != nil {
			return acceptedLoginPending
		}
		return acceptedLoginConnected
	case acceptedLoginPending, acceptedLoginCanceled:
		return outcome
	}
	if s.cancellationRequested(state) {
		return acceptedLoginCanceled
	}
	version, err := s.owners.SessionVersion(ctx, state.ownerID)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidSession) {
			return acceptedLoginRevoked
		}
		return acceptedLoginPending
	}
	if version != state.ownerVersion {
		return acceptedLoginRevoked
	}
	saved, err := s.credentials.Put(ctx, state.ownerID, agents.Codex, "default", content)
	if err != nil {
		return acceptedLoginPending
	}
	version, versionErr := s.owners.SessionVersion(ctx, state.ownerID)
	if versionErr != nil {
		if !errors.Is(versionErr, auth.ErrInvalidSession) {
			return acceptedLoginPending
		}
		version = 0
	}
	if version != state.ownerVersion {
		ctx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
		defer cancel()
		_, _ = s.credentials.DeleteIfCurrent(ctx, state.ownerID, saved)
		return acceptedLoginRevoked
	}
	if outcome := s.commitCodexConnectionAcceptanceLocked(ctx, state.ownerID, state.ownerVersion, state.authGeneration, state.sandboxID, state); outcome != acceptedLoginConnected {
		ctx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
		defer cancel()
		_, _ = s.credentials.DeleteIfCurrent(ctx, state.ownerID, saved)
		return outcome
	}
	return acceptedLoginConnected
}

func (s *Service) finishAcceptedLogin(ctx context.Context, state *flowState) acceptedLoginOutcome {
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	return s.commitCodexConnectionAcceptanceLocked(ctx, state.ownerID, state.ownerVersion, state.authGeneration, state.sandboxID, state)
}

func (s *Service) persistConnectedCodexCheckpoint(ctx context.Context, state *flowState, content []byte) acceptedLoginOutcome {
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	if s.cancellationRequested(state) {
		return acceptedLoginCanceled
	}
	raw, _, err := s.credentials.GetRecord(ctx, state.ownerID, agents.Codex, "connection")
	if err != nil {
		return acceptedLoginPending
	}
	var current codexConnectionMetadata
	if json.Unmarshal(raw, &current) != nil {
		return acceptedLoginPending
	}
	if current.Generation != state.authGeneration || current.SessionID != state.sandboxID || current.Closing || current.Acceptance == codexAcceptancePending {
		return acceptedLoginCanceled
	}
	if _, err := s.credentials.Put(ctx, state.ownerID, agents.Codex, "default", content); err != nil {
		return acceptedLoginPending
	}
	return acceptedLoginConnected
}

func (s *Service) cancelWhenOwnerSessionChanges(ctx context.Context, state *flowState, stop <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			version, err := s.owners.SessionVersion(ctx, state.ownerID)
			if (err == nil && version != state.ownerVersion) || errors.Is(err, auth.ErrInvalidSession) {
				commitMu := s.ownerCommitLock(state.ownerID)
				commitMu.Lock()
				outcome := s.observeCodexAcceptanceLocked(ctx, state)
				if outcome == acceptedLoginConnected {
					commitMu.Unlock()
					return
				}
				if outcome == acceptedLoginPending {
					commitMu.Unlock()
					continue
				}
				s.mu.Lock()
				state.authorityRevoked = true
				s.mu.Unlock()
				commitMu.Unlock()
				state.cancel()
				return
			}
		case <-stop:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) setStatus(state *flowState, status string) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.cancelRequested {
		state.flow.Status = "canceling"
		return
	}
	state.flow.Status = status
}

func (s *Service) setStage(state *flowState, stage string) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	state.flow.Stage = stage
	s.mu.Unlock()
}

func (s *Service) setReason(state *flowState, reason string) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	state.flow.Reason = reason
	s.mu.Unlock()
}

func (s *Service) setCleanupPending(state *flowState) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !state.cancelRequested {
		state.flow.Status = "cleanup_pending"
	}
}

func (s *Service) cancellationRequested(state *flowState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return state.cancelRequested || state.authorityRevoked || state.generation != s.codexGeneration[state.ownerID]
}

func (s *Service) flowCanceled(ctx context.Context, state *flowState) bool {
	return ctx.Err() != nil || s.cancellationRequested(state)
}

func (s *Service) finish(state *flowState, status, message string) {
	defer s.notifyWorkspace(state.ownerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.cancelRequested || state.generation != s.codexGeneration[state.ownerID] {
		status, message = "canceled", ""
	}
	state.flow.Status = status
	state.flow.Error = message
	state.completedAt = time.Now().UTC()
}

type flowWriter struct {
	service *Service
	state   *flowState
}

func (writer flowWriter) Write(value []byte) (int, error) {
	writer.service.mu.Lock()
	defer writer.service.mu.Unlock()
	remaining := maxLoginOutput - len(writer.state.flow.Output)
	if remaining > 0 {
		writer.state.flow.Output += string(value[:min(len(value), remaining)])
	}
	return len(value), nil
}

var _ io.Writer = flowWriter{}

func randomID() (string, error) {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}
