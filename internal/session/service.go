package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/repositories"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/terminaltitle"
)

var ErrNotFound = errors.New("session not found")
var ErrInvalidInput = errors.New("invalid session input")
var ErrToolUnavailable = errors.New("sandbox tool version is unavailable")

type EnvironmentPreparationError struct {
	Profile environment.Profile
}

func (e *EnvironmentPreparationError) Error() string {
	if e.Profile.Status == "failed" {
		return "environment profile preparation failed: " + e.Profile.Failure
	}
	return "environment profile is preparing"
}

type ProvisioningError struct {
	Session Record
}

// CreateNotStartedError means the key had no accepted session, and Create
// failed before attempting to persist the new sandbox intent.
type CreateNotStartedError struct {
	Err error
}

func (e *CreateNotStartedError) Error() string { return e.Err.Error() }
func (e *CreateNotStartedError) Unwrap() error { return e.Err }

type CreationConflictError struct {
	Session Record
	Code    string
}

func (e *CreationConflictError) Error() string { return e.Code }

func (e *ProvisioningError) Error() string {
	if e.Session.Failure != "" {
		return e.Session.Failure
	}
	return "session provisioning failed"
}

const MaxUploadBytes = 10 << 20

type Record struct {
	APIConnectionIDs         []string                         `bson:"api_connection_ids,omitempty" json:"api_connection_ids"`
	Recap                    *recap.Record                    `bson:"recap,omitempty" json:"recap,omitempty"`
	RecapEnabled             *bool                            `bson:"recap_enabled,omitempty" json:"recap_enabled,omitempty"`
	RecapSettingRevision     int64                            `bson:"recap_setting_revision,omitempty" json:"recap_setting_revision,omitempty"`
	Title                    string                           `bson:"title,omitempty" json:"title,omitempty"`
	TaskDescription          string                           `bson:"task_description,omitempty" json:"task_description,omitempty"`
	ReadyForWork             bool                             `bson:"-" json:"ready_for_work"`
	ProjectPreparation       *projectsetup.Preparation        `bson:"-" json:"project_preparation,omitempty"`
	ID                       string                           `bson:"_id" json:"id"`
	OwnerID                  string                           `bson:"owner_id" json:"-"`
	DisplayIdentity          *DisplayIdentity                 `bson:"display_identity,omitempty" json:"display_identity,omitempty"`
	NamespaceSlot            *int                             `bson:"namespace_slot,omitempty" json:"-"`
	RepositoryID             string                           `bson:"repository_id,omitempty" json:"repository_id,omitempty"`
	RepositoryPath           string                           `bson:"repository_path,omitempty" json:"repository_path,omitempty"`
	LaunchMode               string                           `bson:"launch_mode,omitempty" json:"launch_mode"`
	CreationOrigin           CreationOrigin                   `bson:"creation_origin,omitempty" json:"-"`
	AgentSelection           *AgentSelection                  `bson:"agent_selection,omitempty" json:"agent_selection,omitempty"`
	AgentSelectionRevision   int64                            `bson:"agent_selection_revision,omitempty" json:"agent_selection_revision"`
	AgentSelectionUpdateBase *int64                           `bson:"agent_selection_update_base,omitempty" json:"-"`
	ViewRevision             int64                            `bson:"view_revision,omitempty" json:"view_revision"`
	Capabilities             []string                         `bson:"capabilities" json:"capabilities"`
	Tools                    []Tool                           `bson:"tools,omitempty" json:"tools,omitempty"`
	IdempotencyKey           string                           `bson:"idempotency_key" json:"-"`
	RequestFingerprint       string                           `bson:"request_fingerprint,omitempty" json:"-"`
	Status                   State                            `bson:"status" json:"status"`
	ContainerID              string                           `bson:"container_id,omitempty" json:"-"`
	Failure                  string                           `bson:"failure,omitempty" json:"failure,omitempty"`
	ProvisioningPhase        string                           `bson:"provisioning_phase,omitempty" json:"provisioning_phase,omitempty"`
	CleanupPending           bool                             `bson:"cleanup_pending,omitempty" json:"cleanup_pending,omitempty"`
	SandboxImage             string                           `bson:"sandbox_image" json:"-"`
	ProfileID                string                           `bson:"profile_id,omitempty" json:"profile_id,omitempty"`
	ReleaseID                string                           `bson:"release_id,omitempty" json:"release_id,omitempty"`
	ProfileRevision          int64                            `bson:"profile_revision,omitempty" json:"profile_revision,omitempty"`
	Environment              *environment.Resolution          `bson:"environment,omitempty" json:"environment,omitempty"`
	RuntimeProtocol          string                           `bson:"runtime_protocol,omitempty" json:"runtime_protocol,omitempty"`
	RuntimeContract          string                           `bson:"runtime_contract,omitempty" json:"runtime_contract,omitempty"`
	RuntimeIncarnation       string                           `bson:"runtime_incarnation,omitempty" json:"runtime_incarnation,omitempty"`
	RuntimeProfile           *appRuntime.ProcessProfile       `bson:"runtime_profile,omitempty" json:"runtime_profile,omitempty"`
	RuntimeReachable         bool                             `bson:"runtime_reachable" json:"runtime_reachable"`
	ExecutionObservation     *appRuntime.ExecutionObservation `bson:"execution_observation,omitempty" json:"execution_observation,omitempty"`
	ActiveExecutions         int                              `bson:"active_executions" json:"active_executions"`
	InitialTerminal          *InitialTerminalIntent           `bson:"initial_terminal,omitempty" json:"initial_terminal,omitempty"`
	CreatedAt                time.Time                        `bson:"created_at" json:"created_at"`
	FirstReadyAt             *time.Time                       `bson:"first_ready_at,omitempty" json:"-"`
	FirstWorkReadyAt         *time.Time                       `bson:"first_work_ready_at,omitempty" json:"first_work_ready_at,omitempty"`
	UpdatedAt                time.Time                        `bson:"updated_at" json:"updated_at"`
	Lifecycle                Lifecycle                        `bson:"lifecycle,omitempty" json:"-"`
	DeletionRequestedAt      *time.Time                       `bson:"-" json:"deletion_requested_at,omitempty"`
	DeletionError            string                           `bson:"-" json:"deletion_error,omitempty"`
	DeletionPhase            string                           `bson:"-" json:"deletion_phase,omitempty"`
	LastDeleteOutcome        string                           `bson:"-" json:"last_delete_outcome,omitempty"`
	CloseCheckResult         *CloseReport                     `bson:"-" json:"close_check,omitempty"`
	OperationID              string                           `bson:"-" json:"operation_id,omitempty"`
	Provisioning             *ProvisioningProjection          `bson:"-" json:"provisioning,omitempty"`
	Incompatibility          *IncompatibilityProjection       `bson:"-" json:"incompatibility,omitempty"`
	Recovery                 *RecoveryProjection              `bson:"-" json:"recovery,omitempty"`
	Services                 []ServiceProjection              `bson:"-" json:"services,omitempty"`

	// Messenger and MessengerScope encode the sandbox's current position.
	// The legacy boolean is true only for All.
	Messenger      bool   `bson:"messenger,omitempty" json:"-"`
	MessengerScope string `bson:"messenger_scope,omitempty" json:"-"`

	Checkout                      *Checkout `bson:"checkout,omitempty" json:"-"`
	RepositoryOrigin              string    `bson:"repository_origin,omitempty" json:"-"`
	ExcludeFromRecentRepositories bool      `bson:"exclude_from_recent_repositories,omitempty" json:"-"`

	// RepositoryWebURL, CheckoutBranch and CheckoutCommit come from the
	// frozen preparation plan: the repository's page, the branch the
	// workspace is cloned from, and the commit the clone checked out.
	// Sandboxes whose preparation recorded none of them show none.
	RepositoryWebURL string `bson:"-" json:"repository_web_url,omitempty"`
	CheckoutBranch   string `bson:"-" json:"checkout_branch,omitempty"`
	CheckoutCommit   string `bson:"-" json:"checkout_commit,omitempty"`
}

type ServiceProjection struct {
	ID         string `json:"id"`
	Version    string `json:"version"`
	Image      string `json:"image"`
	Connection string `json:"connection"`
	State      string `json:"state"`
	// StartFailure is why the service did not start with this sandbox, or
	// at its last retry; it stays while a retry is recovering.
	StartFailure *ServiceStartFailureProjection `json:"start_failure,omitempty"`
}

type ServiceStartFailureProjection struct {
	Stage      string    `json:"stage"`
	ReasonCode string    `json:"reason_code"`
	ExitCode   *int      `json:"exit_code,omitempty"`
	Message    string    `json:"message"`
	ObservedAt time.Time `json:"observed_at"`
}

type ProvisioningProjection struct {
	State                      string     `json:"state"`
	ServiceID                  string     `json:"service_id,omitempty"`
	ReasonCode                 string     `json:"reason_code,omitempty"`
	Message                    string     `json:"message,omitempty"`
	Attempt                    int        `json:"attempt"`
	MaxAttempts                int        `json:"max_attempts"`
	NextRetryAt                *time.Time `json:"next_retry_at,omitempty"`
	StartedAt                  time.Time  `json:"started_at"`
	StageStartedAt             time.Time  `json:"stage_started_at"`
	LastProgressAt             time.Time  `json:"last_progress_at"`
	Deadline                   time.Time  `json:"deadline"`
	CleanupPending             bool       `json:"cleanup_pending"`
	CleanupBlockedReason       string     `json:"cleanup_blocked_reason,omitempty"`
	OperationID                string     `json:"operation_id"`
	Revision                   int64      `json:"revision"`
	Stage                      string     `json:"stage"`
	Substage                   string     `json:"substage,omitempty"`
	Tool                       string     `json:"tool,omitempty"`
	Version                    string     `json:"version,omitempty"`
	RequestAccepted            bool       `json:"request_accepted"`
	ToolsReady                 bool       `json:"tools_ready"`
	WorkspaceStarted           bool       `json:"workspace_started"`
	WorkspacePrepared          bool       `json:"workspace_prepared"`
	InitialTerminalOperationID string     `json:"initial_terminal_operation_id,omitempty"`
	InitialTerminalReady       bool       `json:"initial_terminal_ready"`
}

// RuntimeIdentity returns the complete durable identity of this session's
// workspace. Every Docker mutation uses this value so a stale/corrupt
// container_id cannot target another resource from the same installation.
func (r Record) RuntimeIdentity() appRuntime.Sandbox {
	identity := appRuntime.Sandbox{
		ContainerID:        r.ContainerID,
		SessionID:          r.ID,
		Role:               appRuntime.RoleWorkspace,
		RuntimeIncarnation: r.RuntimeIncarnation,
	}
	identity.OperationID = r.Lifecycle.Provision.OperationID
	identity.SpecFingerprint = r.Lifecycle.Provision.Spec.Fingerprint
	identity.ImageID = r.Lifecycle.Provision.Spec.BaseImage
	return identity
}

type InitialTerminalIntent struct {
	OperationID  string   `bson:"operation_id" json:"operation_id"`
	Title        string   `bson:"title" json:"title"`
	Argv         []string `bson:"argv" json:"argv"`
	WorkingDir   string   `bson:"working_dir" json:"working_dir"`
	Environment  []string `bson:"environment" json:"environment"`
	Columns      uint     `bson:"columns" json:"columns"`
	Rows         uint     `bson:"rows" json:"rows"`
	LaunchKind   string   `bson:"launch_kind,omitempty" json:"launch_kind,omitempty"`
	RecapEnabled *bool    `bson:"recap_enabled,omitempty" json:"recap_enabled,omitempty"`
	// Frozen on admission so delayed initial-tab recovery uses the same
	// setting without changing the original request fingerprint.
	FrozenRecapEnabled *bool `bson:"frozen_recap_enabled,omitempty" json:"-"`
}

type Tool struct {
	Name                   string     `bson:"name" json:"name"`
	Version                string     `bson:"version" json:"version"`
	RequestedVersion       string     `bson:"requested_version,omitempty" json:"requested_version,omitempty"`
	CatalogRevision        int64      `bson:"catalog_revision,omitempty" json:"catalog_revision,omitempty"`
	CatalogCheckedAt       *time.Time `bson:"catalog_checked_at,omitempty" json:"catalog_checked_at,omitempty"`
	FullAccess             bool       `bson:"full_access" json:"full_access"`
	BundleImage            string     `bson:"bundle_image,omitempty" json:"-"`
	ArtifactKey            string     `bson:"artifact_key,omitempty" json:"-"`
	SourceIdentity         string     `bson:"source_identity,omitempty" json:"-"`
	SourceURL              string     `bson:"source_url,omitempty" json:"-"`
	SourceIntegrity        string     `bson:"source_integrity,omitempty" json:"-"`
	ArtifactPlatform       string     `bson:"artifact_platform,omitempty" json:"-"`
	ArtifactBaseImage      string     `bson:"artifact_base_image,omitempty" json:"-"`
	ArtifactRecipeRevision string     `bson:"artifact_recipe_revision,omitempty" json:"-"`
	AdapterContract        string     `bson:"adapter_contract,omitempty" json:"-"`
	MetadataProvider       string     `bson:"metadata_provider,omitempty" json:"-"`
	CapabilityEvidence     string     `bson:"capability_evidence,omitempty" json:"-"`
}

const CheckoutNone = "none"

// Checkout controls initial repository materialization. Omission keeps the
// default branch checkout and automatic project preparation.
type Checkout struct {
	Mode string `bson:"mode" json:"mode"`
}

type CreationOrigin string

const (
	CreationOriginWeb CreationOrigin = "web"
	CreationOriginAPI CreationOrigin = "api"
)

type CreateRequest struct {
	TaskDescription string
	OwnerID         string
	RepositoryID    string
	Capabilities    []string
	IdempotencyKey  string
	InitialTerminal *InitialTerminalIntent
	ProfileID       string
	ProfileRevision int64
	ReleaseID       string
	AgentFullAccess bool
	LaunchMode      string
	// CreationOrigin is server metadata. Replays keep the origin of the
	// original admission, regardless of how a client authenticates a retry.
	CreationOrigin CreationOrigin
	AgentSelection *AgentSelection
	RecapEnabled   *bool
	// ReportPreWriteFailure lets callers distinguish a safe retry from an
	// ambiguous create. It has no effect on the persisted intent or key.
	ReportPreWriteFailure bool `json:"-"`

	Checkout                      *Checkout
	RepositoryOrigin              string
	ExcludeFromRecentRepositories bool

	// Messenger enables communication between sandboxes. Creating a
	// conversation sets this initial option on its sandbox.
	Messenger      bool
	MessengerScope string
}

type EnvironmentProfileRepository interface {
	EnvironmentProfile(context.Context, string, string) (environment.Profile, error)
}

type EnvironmentAdmissionRepository interface {
	EnvironmentProfileForAdmission(context.Context, string, string) (environment.Profile, error)
}

type EnvironmentProfileProjector func(context.Context, []environment.Profile, time.Time) ([]environment.Profile, error)

type Repository interface {
	SessionByID(context.Context, string) (Record, error)
	SessionByIdempotencyKey(context.Context, string) (Record, error)
	ListSessions(context.Context, string) ([]Record, error)
	ListRecoverableSessions(context.Context) ([]Record, error)
}

type ActivityRepository interface {
	SetActiveExecutionsProjection(context.Context, string, int, time.Time) (bool, error)
}

// RuntimeActivityRepository accepts observations made by one exact runtime
// incarnation. The repository must atomically reject an observation after
// that incarnation has become unreachable or has been replaced.
type RuntimeActivityRepository interface {
	SetRuntimeActiveExecutionsProjection(context.Context, string, appRuntime.Sandbox, int, time.Time) (bool, error)
}

type Provisioner interface {
	Prepare(context.Context, Record) error
}

type WorkspacePlanner interface {
	BuildPreparationPlan(context.Context, Record) (PreparationPlan, error)
	// MaterializeWorkspace returns the Git access it granted and the Git
	// identity it wrote.
	MaterializeWorkspace(context.Context, Record, PreparationPlan) (MaterializedWorkspace, error)
}

type ImageResolver interface {
	Resolve([]string, []Tool) (string, []Tool, error)
}

type Service struct {
	apiConnections       *apiconnections.Service
	mutationCtx          context.Context
	repository           Repository
	runtime              appRuntime.SandboxRuntime
	images               ImageResolver
	provisioner          Provisioner
	now                  func() time.Time
	logger               *slog.Logger
	operationDiagnostics diagnostics.Window
	lifecycle            LifecycleRepository
	activity             ActivityRepository
	runtimeActivityRepo  RuntimeActivityRepository
	controllerMu         sync.RWMutex
	controller           *Controller
	agentReadiness       appRuntime.AgentLaunchReadiness
	profiles             EnvironmentProfileRepository
	projectProfiles      EnvironmentProfileProjector
	recapChanged         func(string)
}

func (s *Service) SetEnvironmentProfiles(repository EnvironmentProfileRepository, projector ...EnvironmentProfileProjector) {
	s.profiles = repository
	if len(projector) > 0 {
		s.projectProfiles = projector[0]
	}
}

func (s *Service) SetAgentLaunchReadiness(readiness appRuntime.AgentLaunchReadiness) {
	s.agentReadiness = readiness
}

func NewService(repository Repository, sandboxRuntime appRuntime.SandboxRuntime, provisioner Provisioner, images ImageResolver) (*Service, error) {
	return NewServiceWithLogger(repository, sandboxRuntime, provisioner, images, slog.Default())
}

func NewServiceWithLogger(repository Repository, sandboxRuntime appRuntime.SandboxRuntime, provisioner Provisioner, images ImageResolver, logger *slog.Logger) (*Service, error) {
	return NewServiceWithMutationContext(context.Background(), repository, sandboxRuntime, provisioner, images, logger)
}

func NewServiceWithMutationContext(mutationCtx context.Context, repository Repository, sandboxRuntime appRuntime.SandboxRuntime, provisioner Provisioner, images ImageResolver, logger *slog.Logger) (*Service, error) {
	if mutationCtx == nil {
		return nil, errors.New("mutation context is required")
	}
	if repository == nil {
		return nil, errors.New("session repository is required")
	}
	if sandboxRuntime == nil {
		return nil, errors.New("sandbox runtime is required")
	}
	if provisioner == nil {
		return nil, errors.New("workspace provisioner is required")
	}
	if images == nil {
		return nil, errors.New("sandbox image resolver is required")
	}
	if logger == nil {
		return nil, errors.New("logger is required")
	}
	if retained, ok := sandboxRuntime.(interface {
		SetDeletedFilesRepository(appRuntime.DeletedFilesRepository)
	}); ok {
		durable, ok := repository.(appRuntime.DeletedFilesRepository)
		if !ok {
			return nil, errors.New("deleted file retention repository is required")
		}
		retained.SetDeletedFilesRepository(durable)
	}
	lifecycle, lifecycleOK := repository.(LifecycleRepository)
	provisioningRuntime, runtimeOK := sandboxRuntime.(appRuntime.ProvisioningRuntime)
	activity, _ := repository.(ActivityRepository)
	runtimeActivity, _ := repository.(RuntimeActivityRepository)
	service := &Service{mutationCtx: mutationCtx, repository: repository, lifecycle: lifecycle, activity: activity, runtimeActivityRepo: runtimeActivity, runtime: sandboxRuntime, provisioner: provisioner, images: images, now: time.Now, logger: logger}
	if profiles, ok := repository.(EnvironmentProfileRepository); ok {
		service.profiles = profiles
	}
	if lifecycleOK && runtimeOK {
		controller, err := NewController(mutationCtx, 1, lifecycle, provisioningRuntime, sandboxRuntime, provisioner, images, DefaultControllerConfig(), logger)
		if err != nil {
			return nil, err
		}
		controller.SetFacade(service)
		service.controller = controller
	}
	return service, nil
}

func (s *Service) SetController(controller *Controller) error {
	if controller == nil {
		return errors.New("session lifecycle controller is required")
	}
	s.controllerMu.Lock()
	defer s.controllerMu.Unlock()
	s.controller = controller
	controller.SetFacade(s)
	return nil
}

func (s *Service) lifecycleController() (*Controller, error) {
	s.controllerMu.RLock()
	controller := s.controller
	s.controllerMu.RUnlock()
	if controller == nil {
		return nil, errors.New("session lifecycle controller is not running")
	}
	return controller, nil
}

// MutationContext is canceled when this manager loses the installation lease.
// Cleanup work must derive from it so a stale manager fails closed.
func (s *Service) MutationContext() context.Context { return s.mutationCtx }

func (s *Service) SetActiveExecutions(ctx context.Context, id string, count int) error {
	if count < 0 {
		return ErrInvalidInput
	}
	if s.activity == nil {
		return errors.New("session activity repository is unavailable")
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	updated, err := s.activity.SetActiveExecutionsProjection(ctx, id, count, s.now().UTC())
	if err != nil || !updated {
		return errors.Join(errors.New("persist active execution count"), err)
	}
	return nil
}

// SetRuntimeActiveExecutions persists an observation only while the exact
// runtime identity that produced it is still the reachable session runtime.
// Lifecycle-owned projections such as confirmed runtime loss use
// SetActiveExecutions instead and therefore take precedence over stale replies.
func (s *Service) SetRuntimeActiveExecutions(ctx context.Context, record Record, count int) error {
	if count < 0 {
		return ErrInvalidInput
	}
	if s.runtimeActivityRepo == nil {
		return errors.New("runtime activity repository is unavailable")
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	updated, err := s.runtimeActivityRepo.SetRuntimeActiveExecutionsProjection(ctx, record.ID, record.RuntimeIdentity(), count, s.now().UTC())
	if err != nil {
		return errors.Join(errors.New("persist runtime active execution count"), err)
	}
	if !updated {
		return errors.New("runtime activity observation is stale")
	}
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

func (s *Service) checkMutation() error {
	if err := s.mutationCtx.Err(); err != nil {
		return fmt.Errorf("session mutation is fenced: %w", err)
	}
	return nil
}

func (s *Service) Create(ctx context.Context, request CreateRequest) (_ Record, err error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	request.RepositoryID = strings.TrimSpace(request.RepositoryID)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	request.ProfileID = strings.TrimSpace(request.ProfileID)
	if request.LaunchMode == "" {
		request.LaunchMode = LaunchInteractive
	}
	if request.TaskDescription != recap.Normalize(request.TaskDescription) {
		return Record{}, ErrInvalidInput
	}
	request.AgentSelection = cloneAgentSelection(request.AgentSelection)
	if request.InitialTerminal != nil {
		request.InitialTerminal = cloneInitialTerminal(request.InitialTerminal)
		if request.InitialTerminal.LaunchKind == "" {
			request.InitialTerminal.LaunchKind = inferredInitialLaunchKind(request.InitialTerminal.Argv)
		}
		if request.InitialTerminal.Columns == 0 {
			request.InitialTerminal.Columns = 120
		}
		if request.InitialTerminal.Rows == 0 {
			request.InitialTerminal.Rows = 32
		}
	}
	if err := validateCreate(request); err != nil {
		return Record{}, err
	}
	if request.Checkout != nil {
		checkout := *request.Checkout
		request.Checkout = &checkout
	}
	request.Capabilities = normalizedCapabilities(request.Capabilities)
	fingerprint, err := createRequestFingerprint(request)
	if err != nil {
		return Record{}, fmt.Errorf("fingerprint session request: %w", err)
	}
	existing, lookupErr := s.repository.SessionByIdempotencyKey(ctx, request.IdempotencyKey)
	if lookupErr == nil {
		if existing.OwnerID != request.OwnerID || existing.RequestFingerprint != fingerprint {
			return Record{}, ErrInvalidInput
		}
		if existing.Status == StateDeleted {
			return publicRecord(existing), &CreationConflictError{Session: publicRecord(existing), Code: "session_deleted"}
		}
		if existing.Lifecycle.PendingDelete != nil || existing.Lifecycle.Delete != nil {
			return publicRecord(existing), &CreationConflictError{Session: publicRecord(existing), Code: "creation_canceled"}
		}
		if existing.Status == StateProvisioning {
			if controller, controllerErr := s.lifecycleController(); controllerErr == nil {
				controller.Notify(existing.ID)
				if !controller.started.Load() {
					current, driveErr := controller.DriveAccepted(ctx, existing.ID)
					if driveErr != nil {
						return Record{}, driveErr
					}
					if current.Status == StateFailed {
						return current, errors.New(current.Failure)
					}
					return current, nil
				}
			}
		}
		if existing.Status == StateFailed {
			return publicRecord(existing), &ProvisioningError{Session: publicRecord(existing)}
		}
		return publicRecord(existing), nil
	} else if !errors.Is(lookupErr, ErrNotFound) {
		return Record{}, fmt.Errorf("look up idempotent session: %w", lookupErr)
	}
	beforeIntent := true
	defer func() {
		if err != nil && beforeIntent && request.ReportPreWriteFailure {
			err = &CreateNotStartedError{Err: err}
		}
	}()
	var recapEnabled *bool
	switch {
	case request.LaunchMode == LaunchHeadless:
		recapEnabled, err = recap.Resolve(ctx, s.repository, request.OwnerID, request.RecapEnabled)
	case request.InitialTerminal != nil && agents.IsAgent(request.InitialTerminal.LaunchKind):
		request.InitialTerminal.FrozenRecapEnabled, err = recap.Resolve(ctx, s.repository, request.OwnerID, request.InitialTerminal.RecapEnabled)
	}
	if err != nil {
		return Record{}, fmt.Errorf("load default recap preference: %w", err)
	}
	// Only a new session is checked against the catalog: the replay above
	// returns an accepted session even after V1 retired its model or effort.
	if request.AgentSelection != nil {
		if err := request.AgentSelection.Offered(); err != nil {
			return Record{}, err
		}
	}
	if err := allocationUnavailable(s.runtime); err != nil {
		return Record{}, err
	}
	if kind := selectedAgentKind(request); agents.IsAgent(kind) && s.agentReadiness != nil {
		if err := s.agentReadiness.CheckLaunch(ctx, request.OwnerID, kind); err != nil {
			return Record{}, err
		}
	}
	id, err := newSessionID()
	if err != nil {
		return Record{}, err
	}
	now := s.now().UTC()
	capabilities := request.Capabilities
	var image string
	var selectedTools []Tool
	var selectedEnvironment *environment.Resolution
	var apiConnectionIDs []string
	{
		if s.profiles == nil {
			return Record{}, errors.New("environment profile repository is unavailable")
		}
		var profile environment.Profile
		if reader, ok := s.profiles.(EnvironmentAdmissionRepository); ok {
			profile, err = reader.EnvironmentProfileForAdmission(ctx, request.OwnerID, request.ProfileID)
		} else {
			profile, err = s.profiles.EnvironmentProfile(ctx, request.OwnerID, request.ProfileID)
		}
		if err != nil {
			return Record{}, err
		}
		if profile.Revision != request.ProfileRevision {
			return Record{}, environment.ErrProfileConflict
		}
		_, ready := profile.Admit(now)
		if ready == nil {
			if s.projectProfiles != nil {
				rows, err := s.projectProfiles(ctx, []environment.Profile{profile}, now)
				if err != nil {
					return Record{}, err
				}
				profile = rows[0]
			}
			return Record{}, &EnvironmentPreparationError{Profile: profile.PublicAt(now)}
		}
		if request.ReleaseID != "" && request.ReleaseID != ready.ReleaseID() {
			return Record{}, environment.ErrReleaseConflict
		}
		frozen := *ready
		verifier, ok := s.runtime.(appRuntime.LocalImageVerifier)
		if !ok {
			return Record{}, errors.New("local artifact verification is unavailable")
		}
		if verifyErr := verifier.VerifyLocalImage(ctx, frozen.LocalImage); verifyErr != nil {
			if appRuntime.ProvisioningReason(verifyErr) == "local_image_missing" {
				if reporter, ok := s.profiles.(interface {
					ReportUnavailable(context.Context, string, artifact.LocalImage) error
				}); ok {
					if reportErr := reporter.ReportUnavailable(ctx, frozen.WorkspaceBuildKey, frozen.LocalImage); reportErr != nil {
						return Record{}, errors.Join(verifyErr, reportErr)
					}
				}
			}
			return Record{}, verifyErr
		}
		sessionEnvironment := frozen.FreezeForSession()
		selectedEnvironment = &sessionEnvironment
		if s.apiConnections != nil {
			descriptions, e := s.apiConnections.Describe(ctx, profile.APIConnectionIDs)
			if e != nil {
				return Record{}, e
			}
			for _, c := range descriptions {
				apiConnectionIDs = append(apiConnectionIDs, c.ID)
			}
		}
		image = frozen.WorkspaceImage
		for _, selection := range frozen.Tools {
			requestedVersion := selection.Version
			for _, choice := range profile.Definition.Tools {
				if choice.ID == selection.ID && choice.Selector.Kind == environment.SelectLatest {
					requestedVersion = "latest"
				}
			}
			binding := Tool{Name: selection.ID, Version: selection.Version, RequestedVersion: requestedVersion, CatalogRevision: selection.CatalogRev, SourceIdentity: selection.SourceIdentity, ArtifactPlatform: frozen.Platform, ArtifactBaseImage: frozen.BaseImage}
			agent, selected := agents.Lookup(selectedAgentKind(request))
			binding.FullAccess = request.AgentFullAccess && selected && selection.ID == agent.ToolID
			if selection.ID == agents.Codex {
				binding.CapabilityEvidence = frozen.CodexCapabilityEvidence
				binding.AdapterContract = frozen.CodexAdapterContract
				binding.MetadataProvider = frozen.CodexMetadataProvider
			}
			selectedTools = append(selectedTools, binding)
			if capability := toolCapability(selection.ID); capability != "" {
				capabilities = normalizedCapabilities(append(capabilities, capability))
			}
		}
		for _, kind := range agents.Kinds() {
			agent, _ := agents.Lookup(kind)
			if (hasCapability(request.Capabilities, agent.Capability) || selectedAgentKind(request) == kind) && !hasTool(selectedTools, agent.ToolID) {
				return Record{}, ErrToolUnavailable
			}
		}
		if agent, selected := agents.Lookup(selectedAgentKind(request)); request.AgentFullAccess && (!selected || !hasTool(selectedTools, agent.ToolID)) {
			return Record{}, ErrInvalidInput
		}

	}
	if err != nil {
		return Record{}, fmt.Errorf("resolve sandbox tools: %w", err)
	}
	if s.lifecycle == nil {
		return Record{}, errors.New("session lifecycle repository is unavailable")
	}
	record := Record{TaskDescription: request.TaskDescription, ID: id, OwnerID: request.OwnerID, RepositoryID: request.RepositoryID, LaunchMode: request.LaunchMode, AgentSelection: cloneAgentSelection(request.AgentSelection), ViewRevision: 1, Capabilities: capabilities, Tools: selectedTools, IdempotencyKey: request.IdempotencyKey, RequestFingerprint: fingerprint, Status: StateProvisioning, SandboxImage: image, ProfileID: request.ProfileID, ProfileRevision: request.ProfileRevision, Environment: selectedEnvironment, APIConnectionIDs: apiConnectionIDs, InitialTerminal: cloneInitialTerminal(request.InitialTerminal), Lifecycle: NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
	record.RecapEnabled = recapEnabled
	record.Checkout, record.RepositoryOrigin = request.Checkout, request.RepositoryOrigin
	record.CreationOrigin = request.CreationOrigin
	record.ExcludeFromRecentRepositories = request.ExcludeFromRecentRepositories
	record.Messenger, record.MessengerScope = request.Messenger, request.MessengerScope
	record.ReleaseID = selectedEnvironment.ReleaseID()
	if record.AgentSelection != nil {
		record.AgentSelectionRevision = 1
	}
	spec := projectsetup.Spec{Mode: "none"}
	state := "not_configured"
	if request.RepositoryID != "" && request.Checkout == nil {
		spec.Mode, state = "auto", "pending"
	}
	record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{Spec: spec, State: state, Generation: 1}
	stored := record
	var outcome LifecycleWriteOutcome
	beforeIntent = false // an intent write error can mean a lost acknowledgement
	if repository, ok := s.lifecycle.(PersistedIntentRepository); ok {
		stored, outcome, err = repository.InsertSessionIntentRecord(ctx, record, 0)
	} else {
		outcome, err = s.lifecycle.InsertSessionIntent(ctx, record, 0)
	}
	if err != nil {
		return Record{}, fmt.Errorf("persist provisioning session: %w", err)
	}
	if outcome != LifecycleApplied {
		existing, lookupErr := s.repository.SessionByIdempotencyKey(ctx, request.IdempotencyKey)
		if lookupErr != nil {
			return Record{}, fmt.Errorf("load idempotent session: %w", lookupErr)
		}
		if existing.OwnerID != request.OwnerID || existing.RequestFingerprint != fingerprint {
			return Record{}, ErrInvalidInput
		}
		if existing.Status == StateDeleted {
			return publicRecord(existing), &CreationConflictError{Session: publicRecord(existing), Code: "session_deleted"}
		}
		if existing.Lifecycle.PendingDelete != nil || existing.Lifecycle.Delete != nil {
			return publicRecord(existing), &CreationConflictError{Session: publicRecord(existing), Code: "creation_canceled"}
		}
		return publicRecord(existing), nil
	}
	record = stored
	controller, err := s.lifecycleController()
	if err != nil {
		return record, err
	}
	controller.Notify(record.ID)
	controller.audit(LifecycleObservation{Action: "lifecycle_accepted", SessionID: record.ID, OperationID: record.Lifecycle.Provision.OperationID, Step: string(record.Lifecycle.Provision.Step), Outcome: "accepted"})
	if !controller.started.Load() {
		completed, driveErr := controller.DriveAccepted(ctx, record.ID)
		if driveErr != nil {
			return Record{}, driveErr
		}
		if completed.Status == StateFailed {
			return publicRecord(completed), &ProvisioningError{Session: publicRecord(completed)}
		}
		return publicRecord(completed), nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	completed, finished, waitErr := controller.Wait(waitCtx, record.ID, func(current Record) bool {
		return current.Status != StateProvisioning || current.Lifecycle.Retry.Reason == appRuntime.GitLabRateLimitedReason
	})
	if waitErr != nil {
		// The creation intent is already durable. Exhausting only the bounded
		// synchronous-response budget must therefore surface the accepted
		// provisioning record, not turn an in-progress operation into a 503.
		if ctx.Err() == nil && errors.Is(waitErr, context.DeadlineExceeded) {
			return publicRecord(record), nil
		}
		return Record{}, waitErr
	}
	if !finished {
		if completed.ID == "" {
			completed = record
		}
		return publicRecord(completed), nil
	}
	if completed.Status == StateFailed {
		return publicRecord(completed), &ProvisioningError{Session: publicRecord(completed)}
	}
	return publicRecord(completed), nil
}

func inferredInitialLaunchKind(argv []string) string {
	for _, kind := range agents.Kinds() {
		agent, _ := agents.Lookup(kind)
		if slices.Equal(argv, []string{"/bin/bash", "-ic", agent.Launcher + "; exec /bin/bash -i"}) {
			return kind
		}
	}
	return "terminal"
}

func createRequestFingerprint(request CreateRequest) (string, error) {
	// Interactive is the original default request contract, including accepted
	// requests whose clients did not send an explicit mode.
	mode := request.LaunchMode
	if mode == LaunchInteractive {
		mode = ""
	}
	payload := struct {
		TaskDescription string                 `json:"task_description,omitempty"`
		RepositoryID    string                 `json:"repository_id"`
		Capabilities    []string               `json:"capabilities"`
		ProfileID       string                 `json:"profile_id"`
		ProfileRevision int64                  `json:"profile_revision"`
		ReleaseID       string                 `json:"release_id,omitempty"`
		InitialTerminal *InitialTerminalIntent `json:"initial_terminal,omitempty"`
		LaunchMode      string                 `json:"launch_mode,omitempty"`
		AgentSelection  *AgentSelection        `json:"agent_selection,omitempty"`
		AgentFullAccess bool                   `json:"agent_full_access,omitempty"`
		// Messenger is absent when off: a request without it keeps the
		// fingerprint computed by older releases.
		Messenger      bool   `json:"messenger,omitempty"`
		MessengerScope string `json:"messenger_scope,omitempty"`

		Checkout                      *Checkout `json:"checkout,omitempty"`
		RepositoryOrigin              string    `json:"repository_origin,omitempty"`
		ExcludeFromRecentRepositories bool      `json:"exclude_from_recent_repositories,omitempty"`
		RecapEnabled                  *bool     `json:"recap_enabled,omitempty"`
	}{request.TaskDescription, request.RepositoryID, append([]string(nil), request.Capabilities...), request.ProfileID, request.ProfileRevision, request.ReleaseID, cloneInitialTerminal(request.InitialTerminal), mode, cloneAgentSelection(request.AgentSelection), request.AgentFullAccess, request.Messenger, request.MessengerScope, request.Checkout, request.RepositoryOrigin, request.ExcludeFromRecentRepositories, request.RecapEnabled}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func cloneInitialTerminal(value *InitialTerminalIntent) *InitialTerminalIntent {
	if value == nil {
		return nil
	}
	copyValue := *value
	copyValue.Argv = append([]string(nil), value.Argv...)
	copyValue.Environment = append([]string{}, value.Environment...)
	return &copyValue
}

// Reconcile hands the startup inventory to the lifecycle controller. Only
// Controller workers advance sandbox state.
func (s *Service) Reconcile(ctx context.Context) error {
	controller, err := s.lifecycleController()
	if err != nil {
		return err
	}
	records, err := s.repository.ListRecoverableSessions(ctx)
	if err != nil {
		return err
	}
	return controller.reconcileStartup(ctx, records)
}

func requiresNestedSandbox(_ []string, tools []Tool) bool {
	for _, tool := range tools {
		if tool.Name == agents.Codex {
			return !tool.FullAccess
		}
	}
	return false
}

func (s *Service) Get(ctx context.Context, ownerID, id string) (Record, error) {
	record, err := s.repository.SessionByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("load session: %w", err)
	}
	if record.OwnerID != ownerID {
		return Record{}, ErrNotFound
	}
	return publicRecord(record), nil
}

// serviceRetryOpen mirrors the sandbox state required by
// mongodb.Store.RequestServiceRetry for profile start marks.
func serviceRetryOpen(record Record) bool {
	return record.Status == StateReady && record.Lifecycle.PendingDelete == nil && record.Lifecycle.Delete == nil
}

func (s *Service) RetryService(ctx context.Context, ownerID, id, serviceID string) (Record, error) {
	controller, err := s.lifecycleController()
	if err != nil {
		return Record{}, err
	}
	updated, err := controller.admitServiceRetry(ctx, ownerID, id, serviceID)
	if err != nil {
		return Record{}, err
	}
	return publicRecord(updated), nil
}

func (s *Service) List(ctx context.Context, ownerID string) ([]Record, error) {
	records, err := s.repository.ListSessions(ctx, ownerID)
	for i := range records {
		records[i] = publicRecord(records[i])
	}
	return records, err
}

// fullCommitID accepts a lowercase SHA-1 or SHA-256 Git object ID.
func fullCommitID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func publicRecord(record Record) Record {
	if record.LaunchMode == "" {
		record.LaunchMode = LaunchInteractive
	}
	record.Recap = record.VisibleRecap()
	record.AgentSelection = cloneAgentSelection(record.AgentSelection)
	record.RepositoryPath = SafeRepositoryPath(record.RepositoryPath)
	if plan := record.Lifecycle.Provision.Spec.Preparation; record.RepositoryID != "" {
		record.RepositoryWebURL = plan.RepositoryWebURL
		if plan.CloneURL != "" {
			record.CheckoutBranch = plan.DefaultBranch
			if fullCommitID(plan.Commit) {
				record.CheckoutCommit = plan.Commit
			}
		}
	}
	record.ReadyForWork = record.IsReadyForWork()
	if record.Lifecycle.ProjectPreparation != nil {
		value := record.Lifecycle.ProjectPreparation.Clone()
		record.ProjectPreparation = &value
	}
	if record.DisplayIdentity != nil {
		if resolved, ok := ResolveDisplayIdentity(*record.DisplayIdentity); ok {
			record.DisplayIdentity = &resolved
		}
	}
	record.Incompatibility = record.PublicIncompatibility()
	record.Recovery = record.PublicRecovery()
	record.ProvisioningPhase = record.PublicProvisioningPhase()
	if record.Lifecycle.PendingDelete != nil {
		record.DeletionPhase = "pending"
		record.DeletionRequestedAt = &record.Lifecycle.PendingDelete.RequestedAt
		record.OperationID = record.Lifecycle.PendingDelete.OperationID
	}
	if record.Lifecycle.Delete != nil {
		record.DeletionPhase = string(record.Lifecycle.Delete.Step)
		if !record.Lifecycle.Delete.RequestedAt.IsZero() {
			record.DeletionRequestedAt = &record.Lifecycle.Delete.RequestedAt
		}
		if record.Lifecycle.Retry.Step == record.Lifecycle.Delete.Step {
			record.DeletionError = record.Lifecycle.Retry.Reason
		}
		if record.Lifecycle.LastDeleteResult != nil && record.Lifecycle.LastDeleteResult.Outcome == "failed" {
			record.DeletionError = record.Lifecycle.LastDeleteResult.Reason
		}
		record.OperationID = record.Lifecycle.Delete.OperationID
	}
	if record.Lifecycle.LastDeleteResult != nil {
		record.LastDeleteOutcome = record.Lifecycle.LastDeleteResult.Outcome
		record.CloseCheckResult = record.Lifecycle.LastDeleteResult.Report
		if record.OperationID == "" {
			record.OperationID = record.Lifecycle.LastDeleteResult.OperationID
		}
	}
	if record.OperationID == "" && record.Status == StateProvisioning {
		record.OperationID = record.Lifecycle.Provision.OperationID
	}
	record.Provisioning = provisioningProjection(record)
	if record.Environment != nil {
		settings := serviceConnectionSettings(record.Environment.Services)
		for _, manifest := range record.Environment.Services {
			state := "preparing"
			var failure *ServiceStartFailureProjection
			for _, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
				if step.ID != manifest.ID {
					continue
				}
				switch {
				case step.Ready:
					state = step.Health
					if state == "" {
						state = "ready_at_start"
					}
				case failedAtStart(step):
					// Never ready in this sandbox: degraded, or recovering
					// while an explicit retry runs. The detail is absent
					// after a rollback dropped it.
					state = step.Health
					if f := step.StartFailure; f != nil {
						failure = &ServiceStartFailureProjection{Stage: f.Stage, ReasonCode: f.ReasonCode, ExitCode: cloneInt(f.ExitCode), Message: f.Message, ObservedAt: f.At}
					}
				}
			}
			if record.Status == StateDeleted || record.Lifecycle.Delete != nil {
				state = "deleting"
			}
			key := map[string]string{"mongo": "MONGO_URL", "postgres": "DATABASE_URL", "redis": "REDIS_URL"}[manifest.ID]
			record.Services = append(record.Services, ServiceProjection{ID: manifest.ID, Version: manifest.Version, Image: manifest.Image, Connection: settings[key], State: state, StartFailure: failure})
		}
	}
	return record
}

func provisioningProjection(record Record) *ProvisioningProjection {
	if record.Lifecycle.SchemaVersion != LifecycleSchemaVersion {
		return nil
	}
	step := record.Lifecycle.Provision.Step
	projection := &ProvisioningProjection{OperationID: record.Lifecycle.Provision.OperationID, Revision: record.Lifecycle.Revision, Stage: "submitting", RequestAccepted: record.ID != ""}
	provision := record.Lifecycle.Provision
	projection.State = "running"
	projection.StartedAt, projection.StageStartedAt, projection.LastProgressAt, projection.Deadline = provision.StartedAt, provision.StepStartedAt, provision.LastProgressAt, provision.Deadline
	projection.Attempt, projection.MaxAttempts = provision.DispatchAttempts, 3
	projection.ReasonCode = record.Lifecycle.Retry.Reason
	projection.CleanupPending, projection.CleanupBlockedReason = record.CleanupPending, provision.CleanupBlockedReason
	if record.Status == StateFailed {
		projection.State, projection.Message = "failed", record.Failure
	} else if record.Status == StateReady || record.Status == StateRunning {
		projection.State = "ready"
	} else if projection.ReasonCode == appRuntime.GitLabRateLimitedReason {
		projection.State, projection.Message = "retry_wait", gitLabRateLimitWaitMessage
		projection.NextRetryAt = cloneTime(record.Lifecycle.NextAttemptAt)
	} else if record.Lifecycle.Retry.Attempts > 0 && record.Lifecycle.NextAttemptAt != nil {
		projection.State = "retry_wait"
		projection.NextRetryAt = cloneTime(record.Lifecycle.NextAttemptAt)
	}
	if record.InitialTerminal != nil {
		projection.InitialTerminalOperationID = record.InitialTerminal.OperationID
	}
	switch step {
	case StepResolveSpec:
		projection.Stage = "resolving_tools"
	case StepEnsureServiceNetwork, StepEnsureServiceImage, StepEnsureServiceVolume, StepEnsureServiceContainer, StepObserveService:
		projection.ToolsReady = true
		projection.Stage = "preparing_services"
		projection.Substage = string(step)
		if index := nextService(provision.Spec); index >= 0 {
			projection.ServiceID = provision.Spec.ServiceSteps[index].ID
		}
	case StepEnsureDownloadCache, StepEnsureWorkspace, StepWorkspaceRecorded, StepInitialStart:
		projection.ToolsReady = true
		projection.Stage = "creating_workspace"
	case StepMaterializeWorkspace:
		projection.ToolsReady, projection.WorkspaceStarted = true, true
		projection.Stage = "preparing_workspace"
	case StepPrepareRepository, StepVerifyPreparation:
		projection.ToolsReady, projection.WorkspaceStarted = true, true
		if record.RepositoryID != "" && record.Checkout == nil {
			projection.Stage = "cloning_repository"
		} else {
			projection.Stage = "preparing_workspace"
		}
	case StepVerifyRuntime:
		projection.ToolsReady, projection.WorkspaceStarted, projection.WorkspacePrepared = true, true, true
		projection.Stage = "starting_initial_tab"
	case StepComplete, StepObserveReady:
		projection.ToolsReady, projection.WorkspaceStarted, projection.WorkspacePrepared = true, true, true
		projection.InitialTerminalReady = record.IsReadyForWork() || (record.Status == StateRunning && record.Lifecycle.ProjectPreparation == nil)
		projection.Stage = "ready"
	case StepFailed:
		projection.Stage = "failed"
		projection.Substage = string(provision.FailedStep)
	}
	// Project preparation is a projection of the same accepted lifecycle, not a second workflow.
	if p := record.Lifecycle.ProjectPreparation; p != nil && (record.Status == StateReady || record.Status == StateRunning) {
		if p.StartedAt != nil {
			projection.StageStartedAt = *p.StartedAt
		}
		if p.Deadline != nil {
			projection.Deadline = *p.Deadline
		}
		if p.State == "failed" {
			projection.State, projection.Stage, projection.ReasonCode, projection.Message = "failed", "project_preparation", p.ReasonCode, p.Message
		} else if !record.IsReadyForWork() {
			projection.State, projection.Stage = "running", "project_preparation"
			if p.Complete() || p.Phase == "accepted" {
				projection.Stage = "finishing_setup"
			}
			projection.InitialTerminalReady = false
		} else {
			projection.State, projection.Stage = "ready", "ready"
			projection.ReasonCode, projection.Message = "", ""
		}
	}
	// Durable deletion wins over delayed lower-level success or failure.
	if record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil || record.Status == StateDeleting {
		projection.State, projection.Stage = "running", "canceling"
		projection.InitialTerminalReady = false
		projection.Message = ""
		if record.CleanupPending && record.Lifecycle.Provision.CleanupBlockedReason != "" {
			projection.Message = "Could not finish cleanup. Cancel will retry removing this sandbox."
		}
	} else if record.Status == StateDeleted {
		projection.State, projection.Stage, projection.InitialTerminalReady = "deleted", "deleted", false
	}
	return projection
}

func (s *Service) UploadFile(ctx context.Context, ownerID, id, name string, content []byte) (string, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return "", err
	}
	name, valid := AttachmentName(name)
	if (record.Status != StateReady && record.Status != StateRunning) || record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil || !s.resourcesRecovered(record) || !valid || len(content) > MaxUploadBytes {
		return "", ErrInvalidInput
	}
	destination := AttachmentPath(name)
	if err := s.runtime.PutFile(ctx, record.RuntimeIdentity(), destination, content, 0o600); err != nil {
		return "", fmt.Errorf("upload sandbox file: %w", err)
	}
	return destination, nil
}

func (s *Service) ReadFile(ctx context.Context, ownerID, id, name string) ([]byte, error) {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return nil, err
	}
	name, valid := AttachmentName(name)
	if (record.Status != StateReady && record.Status != StateRunning) || !valid {
		return nil, ErrInvalidInput
	}
	reader, ok := s.runtime.(appRuntime.FileReader)
	if !ok {
		return nil, errors.New("sandbox runtime does not support bounded file reads")
	}
	content, err := reader.ReadFile(ctx, record.RuntimeIdentity(), AttachmentPath(name), MaxUploadBytes)
	if err != nil {
		return nil, fmt.Errorf("read sandbox file: %w", err)
	}
	return content, nil
}

func (s *Service) resourcesRecovered(record Record) bool {
	if record.Lifecycle.SchemaVersion != LifecycleSchemaVersion {
		return true
	}
	controller, err := s.lifecycleController()
	return err == nil && record.Lifecycle.OwnerGeneration == controller.generation && record.Lifecycle.ResourcesRecoveredGeneration == controller.generation
}

// AttachmentDirectory is the sandbox directory of uploaded files.
const AttachmentDirectory = "/workspace/attachments"

// AttachmentName is the one rule for a file of AttachmentDirectory: the
// upload, the download and a conversation message that names an uploaded
// file. Spaces around the name are dropped; valid reports a
// name of one path element inside the directory.
func AttachmentName(name string) (normalized string, valid bool) {
	name = strings.TrimSpace(name)
	return name, validFileName(name)
}

// AttachmentPath is the sandbox path of a valid attachment name.
func AttachmentPath(name string) string { return path.Join(AttachmentDirectory, name) }

// validFileName: one path element, so the path stays in the directory
// ("." and ".." would name the directory or its parent).
func validFileName(name string) bool {
	return name != "" && len(name) <= 255 && path.Base(name) == name && name != "." && name != ".." && strings.IndexFunc(name, unicode.IsControl) < 0
}

// ValidateCreate is the admission check Service.Create applies before any side
// effect; callers that build session requests use it to prove their shape.
func ValidateCreate(request CreateRequest) error { return validateCreate(request) }

func validateCreate(request CreateRequest) error {
	if request.RecapEnabled != nil && request.LaunchMode != LaunchHeadless ||
		request.InitialTerminal != nil && request.InitialTerminal.RecapEnabled != nil && !agents.IsAgent(request.InitialTerminal.LaunchKind) {
		return ErrInvalidInput
	}
	if request.Checkout != nil && (request.Checkout.Mode != CheckoutNone || strings.TrimSpace(request.RepositoryID) == "") {
		return ErrInvalidInput
	}
	if request.RepositoryOrigin != "" {
		origin, err := url.Parse(request.RepositoryOrigin)
		if request.Checkout == nil || err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
			(origin.Path != "" && origin.Path != "/") || origin.ForceQuery || origin.RawQuery != "" || origin.Fragment != "" {
			return ErrInvalidInput
		}
	}
	if !ValidMessengerCreate(request.Messenger, request.MessengerScope, strings.TrimSpace(request.RepositoryID)) {
		return ErrInvalidInput
	}
	if request.LaunchMode != "" && request.LaunchMode != LaunchInteractive && request.LaunchMode != LaunchHeadless {
		return ErrInvalidInput
	}
	if request.LaunchMode == LaunchHeadless && request.InitialTerminal != nil || request.AgentSelection != nil && !request.AgentSelection.Valid() {
		return ErrInvalidInput
	}
	if request.OwnerID == "" || strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 256 {
		return ErrInvalidInput
	}
	if request.ProfileID == "" || request.ProfileRevision < 1 {
		return ErrInvalidInput
	}
	if err := (appRuntime.SandboxSpec{SessionID: "validation", Image: "validation"}).Validate(); err != nil {
		return ErrInvalidInput
	}
	normalized := normalizedCapabilities(request.Capabilities)
	if len(normalized) != len(request.Capabilities) {
		return ErrInvalidInput
	}
	if strings.TrimSpace(request.RepositoryID) != "" {
		// A repository requires the capability of its own source.
		source, err := repositories.SourceOf(request.RepositoryID)
		if err != nil || !hasCapability(normalized, source) {
			return ErrInvalidInput
		}
	}
	if initial := request.InitialTerminal; initial != nil {
		_, validTitle := terminaltitle.Normalize(initial.Title)
		if (initial.LaunchKind != "terminal" && !agents.IsAgent(initial.LaunchKind)) || strings.TrimSpace(initial.OperationID) == "" || len(initial.OperationID) > 256 || !validTitle || len(initial.Argv) == 0 || len(initial.Argv) > 128 || (initial.WorkingDir != "/workspace" && !strings.HasPrefix(initial.WorkingDir, "/workspace/")) || len(initial.Environment) > 128 || initial.Columns < 2 || initial.Columns > 500 || initial.Rows < 2 || initial.Rows > 200 {
			return ErrInvalidInput
		}
		for _, arg := range initial.Argv {
			if len(arg) > 16<<10 || strings.ContainsRune(arg, 0) {
				return ErrInvalidInput
			}
		}
	}
	return nil
}

func toolCapability(name string) string {
	for _, kind := range agents.Kinds() {
		agent, _ := agents.Lookup(kind)
		if name == agent.ToolID {
			return agent.Capability
		}
	}
	switch name {
	case "gitlab-cli":
		return repositories.SourceGitLab
	case "github-cli":
		return repositories.SourceGitHub
	}
	return ""
}

func hasCapability(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func normalizedCapabilities(input []string) []string {
	allowed := map[string]bool{repositories.SourceGitLab: true, repositories.SourceGitHub: true}
	for _, kind := range agents.Kinds() {
		agent, _ := agents.Lookup(kind)
		allowed[agent.Capability] = true
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(input))
	for _, capability := range input {
		capability = strings.ToLower(strings.TrimSpace(capability))
		if allowed[capability] && !seen[capability] {
			seen[capability] = true
			result = append(result, capability)
		}
	}
	sort.Strings(result)
	return result
}

func newSessionID() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (s *Service) SetRuntimeExecutionObservation(ctx context.Context, record Record, count int, observation *appRuntime.ExecutionObservation) error {
	repository, ok := s.repository.(interface {
		SetRuntimeExecutionObservationProjection(context.Context, string, appRuntime.Sandbox, int, *appRuntime.ExecutionObservation, time.Time) (bool, error)
	})
	if !ok {
		return s.SetRuntimeActiveExecutions(ctx, record, count)
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	updated, err := repository.SetRuntimeExecutionObservationProjection(ctx, record.ID, record.RuntimeIdentity(), count, observation, s.now().UTC())
	if err != nil {
		return err
	}
	if !updated {
		return errors.New("runtime activity observation is stale")
	}
	return nil
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}
