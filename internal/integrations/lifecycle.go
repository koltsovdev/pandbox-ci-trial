package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const codexConnectionSchemaVersion = 1

type codexConnectionPhase string
type codexConnectionStep string
type codexDispatchState string

const (
	connectionProvisioning codexConnectionPhase = "provisioning"
	connectionAuthorizing  codexConnectionPhase = "awaiting_authorization"
	connectionVerifying    codexConnectionPhase = "verifying"
	connectionActive       codexConnectionPhase = "active"
	connectionRecovering   codexConnectionPhase = "recovering"
	connectionClosing      codexConnectionPhase = "closing"
	connectionClosed       codexConnectionPhase = "closed"
	connectionFailed       codexConnectionPhase = "failed"
	dispatchNotStarted     codexDispatchState   = "not_started"
	dispatchStarted        codexDispatchState   = "started"

	stepResolveSpec          codexConnectionStep = "resolve_spec"
	stepEnsureContainer      codexConnectionStep = "ensure_container"
	stepEnsureTools          codexConnectionStep = "ensure_tools"
	stepObserveTools         codexConnectionStep = "observe_tools"
	stepRecordTools          codexConnectionStep = "record_tools_result"
	stepCleanupTools         codexConnectionStep = "cleanup_tools"
	stepEnsureStart          codexConnectionStep = "ensure_start"
	stepVerifyRuntime        codexConnectionStep = "verify_runtime"
	stepEnsureDeviceLogin    codexConnectionStep = "ensure_device_login"
	stepObserveLogin         codexConnectionStep = "observe_device_login"
	stepVerifyAndAccept      codexConnectionStep = "verify_and_accept"
	stepCleanupInstaller     codexConnectionStep = "cleanup_installer"
	stepCleanupLoginTerminal codexConnectionStep = "cleanup_login_terminal"
	stepRevokeProjection     codexConnectionStep = "revoke_projection"
	stepDeleteOwner          codexConnectionStep = "delete_owner"
	stepClearProjection      codexConnectionStep = "clear_projection"
	stepDeleteConnection     codexConnectionStep = "delete_connection"
)

type codexConnectionRetry struct {
	Attempt       int       `json:"attempt,omitempty"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

type codexConnectionHealth struct {
	Status CodexConnectionStatus `json:"status"`
}

// codexConnectionMetadata is the single encrypted durable authority for a
// Codex connection. The legacy fields retain their JSON names so records from
// the previous implementation can be normalized in-place by the coordinator.
type codexConnectionMetadata struct {
	PrivateHome        *appRuntime.CodexOwnerHome         `json:"private_home,omitempty"`
	Recovery           *codexOwnerRecovery                `json:"recovery,omitempty"`
	Incompatibility    *appRuntime.RuntimeIncompatibility `json:"incompatibility,omitempty"`
	SchemaVersion      int                                `json:"schema_version,omitempty"`
	Revision           int64                              `json:"revision,omitempty"`
	ManagerGeneration  int64                              `json:"manager_generation,omitempty"`
	Phase              codexConnectionPhase               `json:"phase,omitempty"`
	Step               codexConnectionStep                `json:"step,omitempty"`
	OperationID        string                             `json:"operation_id,omitempty"`
	SpecFingerprint    string                             `json:"spec_fingerprint,omitempty"`
	Generation         string                             `json:"generation"`
	SessionID          string                             `json:"session_id"`
	CreatedAt          time.Time                          `json:"created_at,omitempty"`
	LoginDeadline      time.Time                          `json:"login_deadline,omitempty"`
	DisposableVolumes  []appRuntime.DisposableVolume      `json:"disposable_volumes,omitempty"`
	ContainerID        string                             `json:"container_id"`
	ContainerDispatch  codexDispatchState                 `json:"container_dispatch,omitempty"`
	InstallerID        string                             `json:"installer_id,omitempty"`
	InstallerExitCode  *int                               `json:"installer_exit_code,omitempty"`
	InstallerCompleted *time.Time                         `json:"installer_completed_at,omitempty"`
	Image              string                             `json:"image,omitempty"`
	LocalImage         artifact.LocalImage                `json:"local_image"`
	ToolLocalImage     artifact.LocalImage                `json:"tool_local_image"`
	// ToolArtifact is the exact artifact generation selected for
	// ToolLocalImage. Records stored before it existed are completed from
	// the artifact store by the coordinator.
	ToolArtifact       *artifact.Ref          `json:"tool_artifact,omitempty"`
	ToolUnit           *artifact.ToolUnit     `json:"tool_unit,omitempty"`
	ToolImage          string                 `json:"tool_image,omitempty"`
	AgentEnvironment   []string               `json:"agent_environment,omitempty"`
	RuntimeIncarnation string                 `json:"runtime_incarnation,omitempty"`
	LoginExecutionID   string                 `json:"login_execution_id,omitempty"`
	LoginFingerprint   string                 `json:"login_fingerprint,omitempty"`
	LoginTransport     string                 `json:"login_transport,omitempty"`
	Acceptance         string                 `json:"acceptance,omitempty"`
	AcceptedAt         *time.Time             `json:"accepted_at,omitempty"`
	OwnerVersion       int64                  `json:"owner_version,omitempty"`
	Closing            bool                   `json:"closing,omitempty"`
	CloseOperationID   string                 `json:"close_operation_id,omitempty"`
	CloseReason        string                 `json:"close_reason,omitempty"`
	CloseFromPhase     codexConnectionPhase   `json:"close_from_phase,omitempty"`
	CloseFromStep      codexConnectionStep    `json:"close_from_step,omitempty"`
	Retry              codexConnectionRetry   `json:"retry,omitempty"`
	Health             *codexConnectionHealth `json:"health,omitempty"`
}

const (
	codexAcceptancePending        = "pending"
	codexAcceptanceAccepted       = "accepted"
	codexLoginTransportTerminalV1 = "terminal_v1"
)

func (m codexConnectionMetadata) interruptedByManagerRestart() bool {
	// Continue an ambiguous Create. Deleting a newly created owner here could
	// free its name before the older Create lands.
	ambiguousCreate := m.Step == stepEnsureContainer && m.ContainerDispatch == dispatchStarted && m.ContainerID == ""
	switch m.Phase {
	case connectionProvisioning:
		return !ambiguousCreate
	case connectionAuthorizing:
		return true
	case connectionRecovering:
		return m.Acceptance == codexAcceptancePending && !ambiguousCreate
	}
	return false
}

type storedCodexConnection struct {
	Metadata codexConnectionMetadata
	Record   credentials.Record
}

type codexConnectionRepository struct{ credentials *credentials.Service }

func (r codexConnectionRepository) loadCurrent(ctx context.Context) (string, storedCodexConnection, error) {
	raw, record, err := r.credentials.GetRecordByID(ctx, "codex:connection")
	if err != nil {
		return "", storedCodexConnection{}, err
	}
	var metadata codexConnectionMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return record.OwnerID, storedCodexConnection{}, errors.New("invalid Codex connection lifecycle")
	}
	return record.OwnerID, storedCodexConnection{Metadata: metadata, Record: record}, nil
}

func (r codexConnectionRepository) load(ctx context.Context, ownerID string) (storedCodexConnection, error) {
	raw, record, err := r.credentials.GetRecord(ctx, ownerID, agents.Codex, "connection")
	if err != nil {
		return storedCodexConnection{}, err
	}
	var metadata codexConnectionMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return storedCodexConnection{}, errors.New("invalid Codex connection lifecycle")
	}
	return storedCodexConnection{Metadata: metadata, Record: record}, nil
}

func (r codexConnectionRepository) create(ctx context.Context, ownerID string, metadata codexConnectionMetadata) (storedCodexConnection, credentials.WriteOutcome, error) {
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return storedCodexConnection{}, credentials.WriteConflict, err
	}
	record, outcome, err := r.credentials.CreateWithBinding(ctx, ownerID, agents.Codex, "connection", encoded, codexToolBinding(metadata))
	if err == nil && outcome == credentials.WriteConflict {
		previous, e := r.load(ctx, ownerID)
		if e != nil {
			return storedCodexConnection{}, credentials.WriteConflict, e
		}
		if previous.Metadata.Phase == connectionClosed {
			return r.replace(ctx, ownerID, previous, metadata)
		}
	}
	return storedCodexConnection{Metadata: metadata, Record: record}, outcome, err
}

func (r codexConnectionRepository) replace(ctx context.Context, ownerID string, previous storedCodexConnection, next codexConnectionMetadata) (storedCodexConnection, credentials.WriteOutcome, error) {
	next.Revision = previous.Metadata.Revision + 1
	encoded, err := json.Marshal(next)
	if err != nil {
		return storedCodexConnection{}, credentials.WriteConflict, err
	}
	record, outcome, err := r.credentials.ReplaceIfCurrentWithBinding(ctx, ownerID, previous.Record, encoded, codexToolBinding(next))
	return storedCodexConnection{Metadata: next, Record: record}, outcome, err
}

// codexToolStep reports the provisioning steps between storing the selected
// tool image and confirming removal of its installer.
func codexToolStep(step codexConnectionStep) bool {
	switch step {
	case stepEnsureContainer, stepEnsureTools, stepObserveTools, stepRecordTools, stepCleanupTools:
		return true
	}
	return false
}

// codexToolRef is the binding the metadata names. A record stored before
// ToolArtifact existed names only the exact image.
func codexToolRef(m codexConnectionMetadata) artifact.Ref {
	if m.ToolArtifact != nil && m.ToolArtifact.LocalImage == m.ToolLocalImage {
		return *m.ToolArtifact
	}
	return artifact.Ref{LocalImage: m.ToolLocalImage}
}

// codexToolBinding derives the open retention root from the metadata it is
// stored with. The tool image is held from the transition that stores it
// until its installer is confirmed removed; a close or failure keeps it while
// an installer may still exist, and only the closed state releases it.
func codexToolBinding(m codexConnectionMetadata) *credentials.ImageBinding {
	if m.ToolUnit != nil && m.ToolUnit.Validate() == nil && m.Phase != connectionClosed {
		return &credentials.ImageBinding{Unit: m.ToolUnit, Base: &m.LocalImage, Holder: m.Generation}
	}
	if m.ToolLocalImage.Validate() != nil || m.Phase == connectionClosed {
		return nil
	}
	live := codexToolStep(m.Step)
	if m.Phase == connectionClosing || m.Phase == connectionFailed {
		live = live || codexToolStep(m.CloseFromStep) || m.InstallerID != ""
	}
	if !live {
		return nil
	}
	return &credentials.ImageBinding{Artifact: codexToolRef(m), Holder: m.Generation}
}

func normalizeCodexConnection(metadata codexConnectionMetadata) codexConnectionMetadata {
	if metadata.SchemaVersion != 0 {
		return metadata
	}
	metadata.SchemaVersion = codexConnectionSchemaVersion
	if metadata.Revision == 0 {
		metadata.Revision = 1
	}
	if metadata.OperationID == "" {
		metadata.OperationID = metadata.Generation
	}
	switch {
	case metadata.Closing:
		metadata.Phase, metadata.Step = connectionClosing, stepRevokeProjection
	case metadata.Acceptance == codexAcceptanceAccepted || (metadata.ContainerID != "" && metadata.Acceptance == ""):
		metadata.Phase, metadata.Step = connectionActive, stepVerifyAndAccept
	case metadata.ContainerID == "":
		metadata.Phase, metadata.Step = connectionFailed, stepEnsureContainer
		metadata.Retry.Reason = "owner_missing"
	default:
		// Old pending records were written only after the monolithic create had
		// installed tools and started the owner.
		metadata.Phase, metadata.Step = connectionVerifying, stepVerifyAndAccept
	}
	return metadata
}

// PublishRetentionBindings makes the open image binding of the current Codex
// connection match its sealed metadata, and completes ToolArtifact of a
// record stored before it existed. Artifact retention stays disabled until
// this succeeds for the running manager.
func (s *Service) PublishRetentionBindings(ctx context.Context) error {
	for range 4 {
		ownerID, stored, err := s.connections.loadCurrent(ctx)
		if errors.Is(err, credentials.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		next := normalizeCodexConnection(stored.Metadata)
		if next.ToolUnit == nil && next.ToolArtifact == nil && codexToolBinding(next) != nil {
			finder, ok := s.toolCatalog.(interface {
				ArtifactForLocalImage(context.Context, artifact.LocalImage) (artifact.Ref, bool, error)
			})
			if !ok {
				return errors.New("artifact lookup is unavailable")
			}
			ref, found, err := finder.ArtifactForLocalImage(ctx, next.ToolLocalImage)
			if err != nil {
				return err
			}
			if found {
				next.ToolArtifact = &ref
			}
		}
		want := codexToolBinding(next)
		if reflect.DeepEqual(want, stored.Record.ImageBinding) && reflect.DeepEqual(next, stored.Metadata) {
			return nil
		}
		_, outcome, err := s.connections.replace(ctx, ownerID, stored, next)
		if err != nil {
			return err
		}
		if outcome == credentials.WriteApplied {
			return nil
		}
	}
	return errors.New("codex image binding publication did not converge")
}
