package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

var errCodexLifecycleChanged = errors.New("codex connection lifecycle changed")
var errCodexOwnerCreateRejected = errors.New("codex owner create was rejected before acceptance")

const codexProofRPCTimeout = 10 * time.Second
const closeInterruptedLogin = "manager_restarted_during_login"
const codexSignInUnsupported = "codex_sign_in_unsupported"

const (
	codexOwnerHealthProbeTimeout = 10 * time.Second
	// A Docker bridge can take three seconds to close after a probe times out.
	codexOwnerHealthWriteReserve = 6 * time.Second
)

func codexOwnerHealthProbe(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(codexOwnerHealthProbeTimeout)
	if parent, ok := ctx.Deadline(); ok {
		if latest := parent.Add(-codexOwnerHealthWriteReserve); latest.Before(deadline) {
			deadline = latest
		}
	}
	return context.WithDeadline(ctx, deadline)
}

func (s *Service) ownsCodexManagerGeneration(metadata codexConnectionMetadata) bool {
	return s.managerGeneration == 0 || metadata.ManagerGeneration == s.managerGeneration
}

func (s *Service) transitionCodexConnection(ctx context.Context, state *flowState, phase codexConnectionPhase, step codexConnectionStep, update func(*codexConnectionMetadata)) (storedCodexConnection, error) {
	previous, err := s.connections.load(ctx, state.ownerID)
	if err != nil {
		return storedCodexConnection{}, err
	}
	previous.Metadata = normalizeCodexConnection(previous.Metadata)
	if previous.Metadata.Generation != state.authGeneration || !s.ownsCodexManagerGeneration(previous.Metadata) || previous.Metadata.Phase != phase || previous.Metadata.Step != step {
		return previous, errCodexLifecycleChanged
	}
	next := previous.Metadata
	next.Retry = codexConnectionRetry{}
	update(&next)
	stored, outcome, err := s.replaceCodexConnection(ctx, state.ownerID, previous, next)
	if err != nil {
		return storedCodexConnection{}, err
	}
	if outcome != credentials.WriteApplied {
		current, loadErr := s.connections.load(ctx, state.ownerID)
		if loadErr != nil {
			return storedCodexConnection{}, loadErr
		}
		return current, errCodexLifecycleChanged
	}
	commitMu := s.ownerCommitLock(state.ownerID)
	commitMu.Lock()
	state.connection = &stored.Record
	commitMu.Unlock()
	s.logger.Info("Codex connection lifecycle transition", "event", "codex_connection_transition", "outcome", "accepted", "connection_generation", next.Generation, "manager_generation", next.ManagerGeneration, "sandbox_id", next.SessionID, "operation_id", next.OperationID, "stage", next.Step, "phase", next.Phase, "attempt", next.Retry.Attempt, "reason_code", next.Retry.Reason, "next_attempt_at", next.Retry.NextAttemptAt, "image_id", next.Image, "artifact_image_id", next.ToolImage)
	return stored, nil
}

func codexProvisioningFingerprint(spec appRuntime.SandboxSpec, operationID string) string {
	payload := struct {
		Spec        appRuntime.SandboxSpec `json:"spec"`
		OperationID string                 `json:"operation_id"`
	}{spec, operationID}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (s *Service) codexOwnerAgentEnvironment(state *flowState) []string {
	environment := []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + state.authGeneration}
	if boundary, ok := s.loginBoundary.(codexLoginAgentEnvironment); ok {
		for _, entry := range boundary.CodexLoginAgentEnvironment() {
			if !strings.HasPrefix(entry, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=") {
				environment = append(environment, entry)
			}
		}
	}
	return environment
}

func (s *Service) provisionCodexOwner(ctx context.Context, state *flowState) (sandbox appRuntime.Sandbox, identity appRuntime.AgentIdentity, resultErr error) {
	neverDispatched := false
	defer func() {
		if resultErr != nil && neverDispatched {
			resultErr = errors.Join(resultErr, errCodexOwnerCreateRejected)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
		}
		stored, err := s.connections.load(ctx, state.ownerID)
		if err != nil {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
		}
		metadata := normalizeCodexConnection(stored.Metadata)
		if metadata.Phase == connectionRecovering && state.recoveryOperation == "" {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errCodexLifecycleChanged
		}
		if state.recoveryOperation != "" && (metadata.OperationID != state.recoveryOperation || metadata.Phase != connectionRecovering) {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errCodexLifecycleChanged
		}

		if metadata.Generation != state.authGeneration || !s.ownsCodexManagerGeneration(metadata) {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errCodexLifecycleChanged
		}
		if metadata.Phase == connectionClosing || metadata.Phase == connectionClosed {
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, context.Canceled
		}
		if !metadata.Retry.NextAttemptAt.IsZero() && time.Now().UTC().Before(metadata.Retry.NextAttemptAt) {
			if !waitUntilCodexLifecycleRetry(ctx, metadata.Retry.NextAttemptAt) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, ctx.Err()
			}
			continue
		}
		retry := func(reason string, causes ...error) error {
			cause := errors.Join(causes...)
			if permanentCodexProvisioningError(cause) {
				return cause
			}
			attrs := []slog.Attr{slog.String("connection_generation", metadata.Generation), slog.String("operation_id", metadata.OperationID), slog.String("container_id", metadata.ContainerID), slog.String("stage", string(metadata.Step)), slog.String("reason_code", reason), slog.Int("attempt", metadata.Retry.Attempt+1), slog.Int64("manager_generation", metadata.ManagerGeneration)}
			s.connectionObservation(ctx, state.ownerID+":provision:"+metadata.OperationID, "codex_owner_provision", string(metadata.Step)+"/"+reason, attrs, cause)

			_, transitionErr := s.transitionCodexConnection(ctx, state, metadata.Phase, metadata.Step, func(next *codexConnectionMetadata) {
				next.Retry = codexLifecycleRetry(metadata.Retry.Attempt, reason)
			})
			if errors.Is(transitionErr, errCodexLifecycleChanged) {
				return nil
			}
			return transitionErr
		}
		switch metadata.Step {
		case stepResolveSpec:
			if s.toolCatalog == nil {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.New("local tool catalog is unavailable")
			}
			baseLocal, unit, err := s.toolCatalog.ReadyMountedCodex(ctx)
			if err != nil {
				if retryErr := retry("tool_catalog_unavailable", err); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(err, retryErr)
				}
				continue
			}
			if unit == nil {
				if retryErr := retry("codex_tool_preparing"); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, retryErr
				}
				continue
			}
			if !unit.CodexAuthOwner {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, &appRuntime.ProvisioningFault{
					Outcome: appRuntime.OutcomePermanentFailure, Reason: codexSignInUnsupported,
				}
			}
			verifier, ok := s.runtime.(appRuntime.LocalImageVerifier)
			if !ok {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.New("local artifact verification is unavailable")
			}
			if err := verifier.VerifyLocalImage(ctx, baseLocal); err != nil {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
			baseImage := baseLocal.ImageID
			if verifier, ok := s.runtime.(appRuntime.RoleRuntimeImageVerifier); ok {
				if err := verifier.VerifyRoleRuntimeImage(ctx, baseImage, appRuntime.RoleLogin); err != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
				}
			}
			if metadata.PrivateHome == nil {
				storage, ok := s.runtime.(appRuntime.CodexOwnerStorageRuntime)
				if !ok {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.New("private owner storage is unavailable")
				}
				home, err := storage.EnsureCodexOwnerHome(ctx, metadata.Generation)
				if err != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
				}
				_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, metadata.Step, func(next *codexConnectionMetadata) { next.PrivateHome = &home })
				if err != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
				}
				continue
			}
			spec, freezeErr := s.provisioningFreezer.FreezeProvisioningSpec(appRuntime.SandboxSpec{
				SessionID: metadata.SessionID, Image: baseImage, LocalImage: baseLocal, Role: appRuntime.RoleLogin,
				AgentRuntime: true, CodexAuthProjection: true, CodexAuthOwner: true, PrivateHome: metadata.PrivateHome,
				AgentEnvironment: s.codexOwnerAgentEnvironment(state),
				ToolUnits:        codexUnitMounts(unit),
			})
			if freezeErr != nil {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, freezeErr
			}
			fingerprint := codexProvisioningFingerprint(spec, metadata.OperationID)
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepResolveSpec, func(next *codexConnectionMetadata) {
				next.Image, next.ToolImage = baseImage, ""
				next.LocalImage, next.ToolLocalImage = baseLocal, artifact.LocalImage{}
				// The same write stores the open binding that holds this
				// generation; it is confirmed before the next external step.
				next.ToolUnit = unit
				next.ToolArtifact = nil
				next.AgentEnvironment = append([]string(nil), spec.AgentEnvironment...)
				next.SpecFingerprint, next.Step = fingerprint, stepEnsureContainer
			})
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepEnsureContainer:
			if metadata.Recovery != nil && !metadata.Recovery.StopConfirmed {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errCodexRecoveryPending
			}
			if err := s.confirmCodexToolBinding(ctx, metadata); err != nil {
				if retryErr := retry("tool_binding_unconfirmed", err); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, retryErr
				}
				continue
			}
			if metadata.ContainerDispatch == dispatchNotStarted {
				started, transitionErr := s.transitionCodexConnection(ctx, state, metadata.Phase, stepEnsureContainer, func(next *codexConnectionMetadata) {
					next.ContainerDispatch = dispatchStarted
				})
				if errors.Is(transitionErr, errCodexLifecycleChanged) {
					continue
				}
				if transitionErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, transitionErr
				}
				metadata = normalizeCodexConnection(started.Metadata)
				neverDispatched = true
				if ctx.Err() != nil {
					proofErr := s.recordCodexOwnerNotDispatched(s.mutationCtx, state, metadata.OperationID)
					if proofErr != nil && !errors.Is(proofErr, errCodexLifecycleChanged) {
						return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, proofErr
					}
					s.wakeCodexConnectionCoordinator()
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, ctx.Err()
				}
			}
			spec := appRuntime.SandboxSpec{SessionID: metadata.SessionID, Image: metadata.Image, LocalImage: metadata.LocalImage, Role: appRuntime.RoleLogin, AgentRuntime: true, CodexAuthProjection: true, CodexAuthOwner: true, PrivateHome: metadata.PrivateHome, AgentEnvironment: append([]string(nil), metadata.AgentEnvironment...)}
			spec.ToolUnits = codexUnitMounts(metadata.ToolUnit)
			// Only this live executor's first marker and exclusively known non-dispatch
			// outcomes prove absence. An inherited marker or any earlier ambiguous
			// attempt keeps its obligation even if a later preflight fails.
			result, ensureErr := s.provisioningRuntime.EnsureSandbox(ctx, appRuntime.ProvisioningSpec{SandboxSpec: spec, OperationID: metadata.OperationID, SpecFingerprint: metadata.SpecFingerprint})
			var missing *appRuntime.ToolUnitUnavailable
			if errors.As(ensureErr, &missing) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, s.recordMissingCodexUnit(ctx, missing)
			}
			rejected := result.Outcome == appRuntime.OutcomeRejected || result.Outcome == appRuntime.OutcomePermanentFailure
			neverDispatched = neverDispatched && (result.Outcome == appRuntime.OutcomeNotDispatched || rejected)
			if rejected {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(ensureErr, fmt.Errorf("ensure Codex owner rejected: %s", result.Reason))
			}
			if ensureErr != nil && result.Outcome != appRuntime.OutcomeConfirmed {
				if errors.Is(ensureErr, appRuntime.ErrSandboxIdentityMismatch) || result.Outcome == appRuntime.OutcomeIdentityConflict {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, appRuntime.ErrSandboxIdentityMismatch
				}
				if retryErr := retry("container_create_unknown", ensureErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(ensureErr, retryErr)
				}
				continue
			}
			if result.Outcome != appRuntime.OutcomeConfirmed {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, fmt.Errorf("ensure Codex owner: %s", result.Reason)
			}
			if ctx.Err() != nil {
				lateCtx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
				recordErr := s.recordLateCodexOwner(lateCtx, state, result.Sandbox)
				cancel()
				if recordErr != nil && !errors.Is(recordErr, errCodexLifecycleChanged) {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, recordErr
				}
				s.wakeCodexConnectionCoordinator()
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, ctx.Err()
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepEnsureContainer, func(next *codexConnectionMetadata) {
				next.ContainerID, next.Step = result.Sandbox.ContainerID, stepEnsureTools
				if metadata.ToolUnit != nil {
					next.Step = stepEnsureStart
				}
				next.DisposableVolumes = append([]appRuntime.DisposableVolume(nil), result.Sandbox.DisposableVolumes...)
			})
			if errors.Is(err, errCodexLifecycleChanged) {
				// Create may complete after Cancel durably changed the phase. Publish
				// the exact external identity into that closing generation so its sole
				// cleanup owner can remove it.
				if recordErr := s.recordLateCodexOwner(ctx, state, result.Sandbox); recordErr != nil && !errors.Is(recordErr, errCodexLifecycleChanged) {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, recordErr
				}
				s.wakeCodexConnectionCoordinator()
			}
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepEnsureTools:
			if err := s.confirmCodexToolBinding(ctx, metadata); err != nil {
				if retryErr := retry("tool_binding_unconfirmed", err); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, retryErr
				}
				continue
			}
			stepID := metadata.OperationID + "-codex-tool"
			owner := appRuntime.Sandbox{ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin}
			result, ensureErr := s.provisioningRuntime.EnsureToolInstaller(ctx, appRuntime.ToolInstallerSpec{Workspace: owner, Index: 0, Bundle: appRuntime.ToolBundle{Name: agents.Codex, Image: metadata.ToolImage, LocalImage: metadata.ToolLocalImage}, OperationID: metadata.OperationID, StepID: stepID, SpecFingerprint: metadata.SpecFingerprint})
			if result.Sandbox.ContainerID != "" && result.Sandbox.ContainerID != metadata.InstallerID {
				_, transitionErr := s.transitionCodexConnection(ctx, state, metadata.Phase, stepEnsureTools, func(next *codexConnectionMetadata) {
					next.InstallerID = result.Sandbox.ContainerID
				})
				if transitionErr != nil && !errors.Is(transitionErr, errCodexLifecycleChanged) {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, transitionErr
				}
				if ensureErr != nil || result.Outcome != appRuntime.OutcomeConfirmed {
					continue
				}
			}
			if ensureErr != nil || result.Outcome == appRuntime.OutcomeUnknown || result.Outcome == appRuntime.OutcomePending {
				if retryErr := retry("installer_create_unknown", ensureErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(ensureErr, retryErr)
				}
				continue
			}
			if result.Outcome != appRuntime.OutcomeConfirmed {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, &appRuntime.ProvisioningFault{Outcome: result.Outcome, Reason: result.Reason, Cause: ensureErr}
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepEnsureTools, func(next *codexConnectionMetadata) {
				next.InstallerID, next.Step = result.Sandbox.ContainerID, stepObserveTools
			})
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepObserveTools:
			installer := appRuntime.Sandbox{ContainerID: metadata.InstallerID, SessionID: metadata.SessionID, Role: "tool-installer"}
			identity := appRuntime.OperationIdentity{SessionID: metadata.SessionID, Role: "tool-installer", OperationID: metadata.OperationID, StepID: metadata.OperationID + "-codex-tool", ToolIndex: 0, ToolName: agents.Codex, SpecFingerprint: metadata.SpecFingerprint, ImageID: metadata.ToolImage}
			result, observeErr := s.provisioningRuntime.ObserveToolInstaller(ctx, installer, identity)
			if observeErr != nil || result.Outcome == appRuntime.OutcomePending || result.Outcome == appRuntime.OutcomeUnknown {
				if retryErr := retry("installer_result_pending", observeErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(observeErr, retryErr)
				}
				continue
			}
			if result.Outcome != appRuntime.OutcomeConfirmed || result.ExitCode == nil || *result.ExitCode != 0 {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomePermanentFailure, Reason: "codex_tool_install_failed", Cause: observeErr}
			}
			exitCode := *result.ExitCode
			completedAt := result.ObservedAt.UTC()
			if completedAt.IsZero() {
				completedAt = time.Now().UTC()
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepObserveTools, func(next *codexConnectionMetadata) {
				next.InstallerExitCode = &exitCode
				next.InstallerCompleted = &completedAt
				next.Step = stepRecordTools
			})
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepRecordTools:
			if metadata.InstallerExitCode == nil || *metadata.InstallerExitCode != 0 || metadata.InstallerCompleted == nil {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.New("codex tool result is not durably recorded")
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepRecordTools, func(next *codexConnectionMetadata) { next.Step = stepCleanupTools })
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepCleanupTools:
			installer := appRuntime.Sandbox{ContainerID: metadata.InstallerID, SessionID: metadata.SessionID, Role: "tool-installer"}
			identity := appRuntime.OperationIdentity{SessionID: metadata.SessionID, Role: "tool-installer", OperationID: metadata.OperationID, StepID: metadata.OperationID + "-codex-tool", ToolIndex: 0, ToolName: agents.Codex, SpecFingerprint: metadata.SpecFingerprint, ImageID: metadata.ToolImage}
			result, cleanupErr := s.provisioningRuntime.RemoveCompletedToolInstaller(ctx, installer, identity)
			if cleanupErr != nil || result.Outcome == appRuntime.OutcomeUnknown || result.Outcome == appRuntime.OutcomePending {
				if retryErr := retry("installer_cleanup_unknown", cleanupErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(cleanupErr, retryErr)
				}
				continue
			}
			if result.Outcome != appRuntime.OutcomeConfirmed {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, &appRuntime.ProvisioningFault{Outcome: result.Outcome, Reason: result.Reason, Cause: cleanupErr}
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepCleanupTools, func(next *codexConnectionMetadata) { next.Step = stepEnsureStart })
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepEnsureStart:
			if metadata.Recovery != nil {
				storage := s.runtime.(appRuntime.CodexOwnerStorageRuntime)
				if err := storage.StopCodexOwner(ctx, metadata.Recovery.Predecessor); err != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
				}
			}
			owner := appRuntime.Sandbox{ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin}
			identity := appRuntime.OperationIdentity{SessionID: metadata.SessionID, Role: appRuntime.RoleLogin, OperationID: metadata.OperationID, SpecFingerprint: metadata.SpecFingerprint, ImageID: metadata.Image}
			result, startErr := s.provisioningRuntime.EnsureInitialStart(ctx, owner, identity)
			if result.Outcome == appRuntime.OutcomePermanentFailure || result.Outcome == appRuntime.OutcomeIdentityConflict {
				if result.Outcome == appRuntime.OutcomePermanentFailure {
					if missing := appRuntime.RejectedToolUnit(result.Sandbox, codexUnitMounts(metadata.ToolUnit)); missing != nil {
						startErr = errors.Join(startErr, s.recordMissingCodexUnit(ctx, missing))
					}
				}
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, &appRuntime.ProvisioningFault{Outcome: result.Outcome, Reason: result.Reason, Cause: startErr}
			}
			if startErr != nil || result.Outcome == appRuntime.OutcomeUnknown || result.Outcome == appRuntime.OutcomePending {
				if retryErr := retry("owner_start_unknown", startErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(startErr, retryErr)
				}
				continue
			}
			if result.Outcome != appRuntime.OutcomeConfirmed {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.New(result.Reason)
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepEnsureStart, func(next *codexConnectionMetadata) { next.Step = stepVerifyRuntime })
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
		case stepVerifyRuntime:
			sandbox := appRuntime.Sandbox{ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin}
			bridge, bridgeErr := s.agentRuntime.OpenAgent(ctx, sandbox)
			if bridgeErr != nil {
				if metadata.ToolUnit != nil && errors.Is(bridgeErr, appRuntime.ErrSandboxContainerStopped) {
					operation := appRuntime.OperationIdentity{SessionID: metadata.SessionID, Role: appRuntime.RoleLogin, OperationID: metadata.OperationID, SpecFingerprint: metadata.SpecFingerprint, ImageID: metadata.Image}
					observed, observeErr := s.provisioningRuntime.ObserveSandbox(ctx, sandbox, operation)
					if observeErr == nil && observed.Outcome == appRuntime.OutcomeConfirmed {
						if missing := appRuntime.RejectedToolUnit(observed.Sandbox, codexUnitMounts(metadata.ToolUnit)); missing != nil {
							return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, s.recordMissingCodexUnit(ctx, missing)
						}
					}
				}
				if errors.Is(bridgeErr, appRuntime.ErrUnsupportedRuntime) || errors.Is(bridgeErr, appRuntime.ErrSandboxIdentityMismatch) {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, bridgeErr
				}
				if retryErr := retry("owner_handshake_unavailable", bridgeErr); retryErr != nil {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, errors.Join(bridgeErr, retryErr)
				}
				continue
			}
			identity := bridge.Identity()
			bridge.Close()
			if !identity.SupportsCurrentContract() || identity.Incarnation == "" || identity.Role != appRuntime.RoleLogin || identity.SessionID != metadata.SessionID || !identity.HasCapability(appRuntime.CapabilityCodexAuthOwnerBootstrapV1) || !identity.CodexAuthOwner.Valid(metadata.Generation) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, appRuntime.ErrRuntimeUpgradeRequired
			}
			_, err = s.transitionCodexConnection(ctx, state, metadata.Phase, stepVerifyRuntime, func(next *codexConnectionMetadata) {
				next.RuntimeIncarnation = identity.Incarnation
				next.Incompatibility = nil
				next.LoginTransport = codexLoginTransportTerminalV1
				if metadata.Recovery != nil && metadata.Acceptance == codexAcceptanceAccepted {
					next.Step = stepVerifyAndAccept
				} else {
					next.Phase, next.Step = connectionAuthorizing, stepEnsureDeviceLogin
				}
			})
			if err != nil && !errors.Is(err, errCodexLifecycleChanged) {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, err
			}
			continue
		case stepEnsureDeviceLogin, stepObserveLogin, stepVerifyAndAccept:
			if metadata.Step == stepEnsureDeviceLogin && (metadata.LoginExecutionID == "" || metadata.LoginFingerprint == "") {
				loginID := "codex-login-" + metadata.Generation
				digest := sha256.Sum256([]byte(metadata.Generation + "\x00" + metadata.SessionID + "\x00" + metadata.RuntimeIncarnation))
				fingerprint := hex.EncodeToString(digest[:])
				_, transitionErr := s.transitionCodexConnection(ctx, state, connectionAuthorizing, stepEnsureDeviceLogin, func(next *codexConnectionMetadata) {
					next.LoginExecutionID, next.LoginFingerprint = loginID, fingerprint
				})
				if transitionErr != nil && !errors.Is(transitionErr, errCodexLifecycleChanged) {
					return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, transitionErr
				}
				continue
			}
			sandbox := appRuntime.Sandbox{ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin, RuntimeIncarnation: metadata.RuntimeIncarnation}
			bridge, bridgeErr := s.agentRuntime.OpenAgent(ctx, sandbox)
			if bridgeErr != nil {
				return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, bridgeErr
			}
			identity := bridge.Identity()
			bridge.Close()
			return sandbox, identity, nil
		default:
			return appRuntime.Sandbox{}, appRuntime.AgentIdentity{}, fmt.Errorf("unsupported Codex lifecycle step %q", metadata.Step)
		}
	}
}

func codexLifecycleRetry(attempt int, reason string) codexConnectionRetry {
	if attempt < 0 {
		attempt = 0
	}
	delay := time.Second << min(attempt, 6)
	return codexConnectionRetry{Attempt: attempt + 1, NextAttemptAt: time.Now().UTC().Add(delay), Reason: reason}
}

func waitUntilCodexLifecycleRetry(ctx context.Context, deadline time.Time) bool {
	delay := time.Until(deadline)
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Service) recordLateCodexOwner(ctx context.Context, state *flowState, sandbox appRuntime.Sandbox) error {
	containerID := sandbox.ContainerID
	for {
		stored, err := s.connections.load(ctx, state.ownerID)
		if err != nil {
			return err
		}
		metadata := normalizeCodexConnection(stored.Metadata)
		if metadata.Generation != state.authGeneration || !s.ownsCodexManagerGeneration(metadata) || metadata.Phase != connectionClosing || (state.recoveryOperation != "" && metadata.OperationID != state.recoveryOperation) {
			return errCodexLifecycleChanged
		}
		if metadata.ContainerID != "" {
			if metadata.ContainerID != containerID {
				return errors.New("codex owner identity changed during late create")
			}
		}
		metadata.ContainerID = containerID
		if err := retainOwnerVolumes(&metadata, sandbox); err != nil {
			return err
		}
		_, outcome, err := s.replaceCodexConnection(ctx, state.ownerID, stored, metadata)
		if err != nil {
			return err
		}
		if outcome == credentials.WriteApplied {
			return nil
		}
	}
}

// recordCodexOwnerNotDispatched publishes the live executor's exact proof that
// it observed cancellation after committing the write-ahead dispatch marker but
// before invoking EnsureSandbox. A replacement backend cannot manufacture this
// proof: an inherited dispatchStarted marker remains ambiguous and is retained
// until inventory or an idempotent Ensure resolves it.
func (s *Service) recordCodexOwnerNotDispatched(ctx context.Context, state *flowState, operationID string) error {
	attempt := 0
	for {
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, codexProofRPCTimeout)
		stored, err := s.connections.load(attemptCtx, state.ownerID)
		cancelAttempt()
		if err != nil {
			if errors.Is(err, credentials.ErrNotFound) {
				return errCodexLifecycleChanged
			}
			if !waitForCodexProofRetry(ctx, attempt) {
				return ctx.Err()
			}
			attempt++
			continue
		}
		metadata := normalizeCodexConnection(stored.Metadata)
		if metadata.Generation != state.authGeneration || metadata.OperationID != operationID || !s.ownsCodexManagerGeneration(metadata) ||
			metadata.Phase != connectionClosing || metadata.ContainerID != "" {
			return errCodexLifecycleChanged
		}
		// A successful CAS whose response was lost is resolved by an exact
		// read-back. Do not make a second write or hand responsibility to the
		// coordinator until this generation's proof is durably visible.
		if metadata.ContainerDispatch == dispatchNotStarted && metadata.CloseReason == "confirmed_missing_owner" {
			return nil
		}
		if metadata.ContainerDispatch != dispatchStarted {
			return errCodexLifecycleChanged
		}
		metadata.ContainerDispatch = dispatchNotStarted
		metadata.CloseReason = "confirmed_missing_owner"
		attemptCtx, cancelAttempt = context.WithTimeout(ctx, codexProofRPCTimeout)
		_, outcome, err := s.replaceCodexConnection(attemptCtx, state.ownerID, stored, metadata)
		cancelAttempt()
		if err != nil {
			if !waitForCodexProofRetry(ctx, attempt) {
				return ctx.Err()
			}
			attempt++
			continue
		}
		if outcome == credentials.WriteApplied {
			return nil
		}
		// A CAS conflict is not an error, but it still requires a fenced read-back
		// before deciding whether another owner superseded this proof.
		if !waitForCodexProofRetry(ctx, attempt) {
			return ctx.Err()
		}
		attempt++
	}
}

func waitForCodexProofRetry(ctx context.Context, attempt int) bool {
	delay := 100 * time.Millisecond * time.Duration(1<<min(attempt, 4))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Service) wakeCodexConnectionCoordinator() {
	s.mu.Lock()
	started := s.coordinatorStarted
	if !started {
		if s.stopping {
			s.mu.Unlock()
			return
		}
		if s.coordinatorOneShot {
			select {
			case s.coordinatorWake <- struct{}{}:
			default:
			}
			s.mu.Unlock()
			return
		}
		s.coordinatorOneShot = true
		s.wg.Add(1)
	}
	s.mu.Unlock()
	if !started {
		go s.runCodexConnectionOneShot()
		return
	}
	select {
	case s.coordinatorWake <- struct{}{}:
	default:
	}
}

func (s *Service) runCodexConnectionOneShot() {
	defer s.wg.Done()
	for {
		ctx, cancel := context.WithTimeout(s.mutationCtx, 20*time.Second)
		err := s.drainCodexConnection(ctx)
		cancel()
		s.markCanceledCodexFlowsAfterCleanupAttempt()
		if err != nil && !errors.Is(err, credentials.ErrNotFound) && !errors.Is(err, context.Canceled) {
			s.connectionObservation(ctx, "coordinator", "codex_connection_reconcile", fmt.Sprintf("%T", err), []slog.Attr{slog.String("stage", "reconciliation"), slog.String("outcome", "failed")}, err)
		}
		// A wake must either reach this pass or start a new one after it exits.
		s.mu.Lock()
		select {
		case <-s.coordinatorWake:
			s.mu.Unlock()
			continue
		default:
			s.coordinatorOneShot = false
			s.mu.Unlock()
			return
		}
	}
}

func (s *Service) markCanceledCodexFlowsAfterCleanupAttempt() {
	_, stored, err := s.connections.loadCurrent(s.mutationCtx)
	if err == nil {
		metadata := normalizeCodexConnection(stored.Metadata)
		if metadata.Phase == connectionClosing {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, state := range s.flows {
		if state.cancelRequested && state.flow.Status != "connected" {
			state.flow.Status = "canceled"
			state.completedAt = time.Now().UTC()
		}
	}
}

func (s *Service) drainCodexConnection(ctx context.Context) error {
	s.coordinatorRunMu.Lock()
	defer s.coordinatorRunMu.Unlock()
	for range 8 {
		_, before, beforeErr := s.connections.loadCurrent(ctx)
		if errors.Is(beforeErr, credentials.ErrNotFound) {
			return nil
		}
		if beforeErr != nil {
			return beforeErr
		}
		err := s.reconcileCodexConnection(ctx)
		if errors.Is(err, errCodexLifecycleChanged) {
			continue
		}
		if err != nil {
			return err
		}
		_, stored, loadErr := s.connections.loadCurrent(ctx)
		if errors.Is(loadErr, credentials.ErrNotFound) {
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if normalizeCodexConnection(stored.Metadata).Phase != connectionClosing {
			return nil
		}
		if stored.Metadata.Revision == before.Metadata.Revision {
			return nil
		}
	}
	return errors.New("codex connection reconciliation did not converge")
}

func (s *Service) runCodexConnectionCoordinator() {
	defer s.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.coordinatorWake:
		case <-timer.C:
		}
		ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
		err := s.drainCodexConnection(ctx)
		cancel()
		if err != nil && !errors.Is(err, credentials.ErrNotFound) && !errors.Is(err, context.Canceled) {
			s.connectionObservation(ctx, "coordinator", "codex_connection_reconcile", fmt.Sprintf("%T", err), []slog.Attr{slog.String("stage", "reconciliation"), slog.String("outcome", "failed")}, err)
		}
		timer.Reset(500 * time.Millisecond)
	}
}

// reconcileCodexConnection is the sole background owner for recovery,
// health publication and close cleanup. Reader endpoints never call it.
func (s *Service) reconcileCodexConnection(ctx context.Context) error {
	ownerID, stored, err := s.connections.loadCurrent(ctx)
	if err != nil {
		return err
	}
	ctx = diagnostics.WithOwnerID(ctx, ownerID)
	metadata := normalizeCodexConnection(stored.Metadata)
	if stored.Metadata.SchemaVersion == 0 {
		normalized, outcome, replaceErr := s.replaceCodexConnection(ctx, ownerID, stored, metadata)
		if replaceErr != nil {
			return replaceErr
		}
		if outcome != credentials.WriteApplied {
			return errCodexLifecycleChanged
		}
		stored, metadata = normalized, normalized.Metadata
	}
	if s.managerGeneration > 0 {
		if metadata.ManagerGeneration > s.managerGeneration {
			return errCodexLifecycleChanged
		}
		if metadata.ManagerGeneration < s.managerGeneration {
			next := metadata
			next.ManagerGeneration = s.managerGeneration
			// Claim the old record and close a pending login in one CAS, before
			// compatibility recovery or a local executor can start it again.
			if metadata.interruptedByManagerRestart() {
				next = closingCodexMetadata(next, closeInterruptedLogin)
			}
			claimed, outcome, replaceErr := s.replaceCodexConnection(ctx, ownerID, stored, next)
			if replaceErr != nil {
				return replaceErr
			}
			if outcome != credentials.WriteApplied {
				return errCodexLifecycleChanged
			}
			stored, metadata = claimed, claimed.Metadata
		}
	}
	probeCtx := ctx
	if metadata.Phase == connectionActive {
		var cancel context.CancelFunc
		probeCtx, cancel = codexOwnerHealthProbe(ctx)
		defer cancel()
		if err := probeCtx.Err(); err != nil {
			return err
		}
	}
	if metadata.ContainerID != "" && metadata.Phase != connectionClosed && metadata.Phase != connectionClosing && metadata.Phase != connectionRecovering && metadata.Incompatibility == nil {
		incompatible, e := s.codexOwnerIncompatibility(probeCtx, metadata)
		if e != nil {
			s.connectionObservation(ctx, ownerID+":compatibility", "codex_owner_recovery", metadata.Generation+"/compatibility_unknown", []slog.Attr{slog.String("operation_id", metadata.OperationID), slog.String("connection_generation", metadata.Generation), slog.String("stage", "compatibility_observation"), slog.String("container_id", metadata.ContainerID)}, e)
			if metadata.Phase == connectionActive {
				next := metadata
				status := CodexConnectionStatus{State: "unavailable", Reason: "owner_unavailable", Generation: metadata.Generation, InstanceID: metadata.RuntimeIncarnation}
				if errors.Is(e, appRuntime.ErrSandboxIdentityMismatch) {
					status.Reason = "owner_recovery_blocked"
					status.RecoveryReason = "owner_identity_unconfirmed"
				}
				next.Health = &codexConnectionHealth{Status: status}
				return s.commitCodexRecoveryUpdate(ctx, ownerID, codexConnectionUpdate{previous: stored, next: next, healthFailure: e})
			}
			return e
		}
		if incompatible != nil {
			return s.recoverIncompatibleCodexOwner(ctx, ownerID, stored, *incompatible)
		}
	}
	switch metadata.Phase {
	case connectionRecovering:
		return s.reconcileCodexRecovery(ctx, ownerID, stored)
	case connectionClosing:
		return s.reconcileCodexClosing(ctx, ownerID, stored)
	case connectionActive:
		status, readErr := s.observeCodexOwnerStatus(probeCtx, metadata, false)
		if status.runtimeIncompatibility != nil {
			return s.recoverIncompatibleCodexOwner(ctx, ownerID, stored, *status.runtimeIncompatibility)
		}
		next := metadata
		next.Health = &codexConnectionHealth{Status: status}
		if status.restartedIncarnation != "" {
			// The owner's runtime agent restarted in the same container: the
			// connection continues with its new incarnation.
			next.RuntimeIncarnation = status.restartedIncarnation
		}
		refreshed, outcome, err := s.writeCodexConnection(ctx, ownerID, codexConnectionUpdate{previous: stored, next: next, healthFailure: readErr})
		if err != nil {
			return err
		}
		if outcome != credentials.WriteApplied {
			return errCodexLifecycleChanged
		}
		if status.restartedIncarnation != "" {
			s.connectionObservation(ctx, ownerID+":restart", "codex_owner_restart_adopted", next.Generation+"/"+next.RuntimeIncarnation, []slog.Attr{slog.String("connection_generation", diagnostics.ID(next.Generation)), slog.String("container_id", diagnostics.ID(next.ContainerID)), slog.String("previous_runtime_incarnation", diagnostics.ID(metadata.RuntimeIncarnation)), slog.String("runtime_incarnation", diagnostics.ID(next.RuntimeIncarnation)), slog.String("state", status.State)}, nil)
		}
		if next.Recovery != nil {
			return s.retireCodexPredecessor(ctx, ownerID, refreshed)
		}
		return nil
	case connectionVerifying:
		if metadata.LoginTransport != codexLoginTransportTerminalV1 {
			return s.reconcileLegacyCodexVerification(ctx, ownerID, stored)
		}
		s.ensureRecoveredCodexFlow(ownerID, stored)
	case connectionProvisioning, connectionAuthorizing:
		s.ensureRecoveredCodexFlow(ownerID, stored)
	}
	return nil
}

func (s *Service) reconcileLegacyCodexVerification(ctx context.Context, ownerID string, stored storedCodexConnection) error {
	metadata := normalizeCodexConnection(stored.Metadata)
	status := s.requestCodexOwnerStatus(ctx, metadata, true)
	if status.State != "connected" {
		return nil
	}
	commitMu := s.ownerCommitLock(ownerID)
	commitMu.Lock()
	outcome := s.commitCodexConnectionAcceptanceLocked(ctx, ownerID, metadata.OwnerVersion, metadata.Generation, metadata.SessionID, nil)
	commitMu.Unlock()
	if outcome == acceptedLoginPending {
		return nil
	}
	if outcome == acceptedLoginRevoked || outcome == acceptedLoginCanceled {
		return s.markCodexConnectionClosing(ctx, ownerID, "browser_authority_revoked")
	}
	if state := s.flowForCodexConnection(ownerID, metadata); state != nil {
		s.adoptConnectedFlow(state)
	}
	return nil
}

func (s *Service) markCodexConnectionClosing(ctx context.Context, ownerID, reason string) error {
	for {
		stored, err := s.connections.load(ctx, ownerID)
		if err != nil {
			return err
		}
		next := normalizeCodexConnection(stored.Metadata)
		if next.Phase == connectionActive || next.Acceptance == codexAcceptanceAccepted {
			return nil
		}
		if next.Phase == connectionClosing {
			return nil
		}
		next = closingCodexMetadata(next, reason)
		if next.CloseOperationID == "" {
			next.CloseOperationID = appRuntime.NewRequestID("codex-rejected-login")
		}
		_, outcome, replaceErr := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if replaceErr != nil {
			return replaceErr
		}
		if outcome == credentials.WriteApplied {
			return nil
		}
	}
}

func (s *Service) ensureRecoveredCodexFlow(ownerID string, stored storedCodexConnection) {
	metadata := normalizeCodexConnection(stored.Metadata)
	commitMu := s.ownerCommitLock(ownerID)
	commitMu.Lock()
	defer commitMu.Unlock()
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return
	}
	for id, flow := range s.flows {
		if flow.ownerID == ownerID && flow.authGeneration == metadata.Generation {
			if flow.sandboxID == metadata.SessionID && flow.flow.Status != "failed" && flow.flow.Status != "canceled" {
				s.mu.Unlock()
				return
			}
			delete(s.flows, id)
		}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	state := &flowState{
		ownerID: ownerID, ownerVersion: metadata.OwnerVersion,
		authGeneration: metadata.Generation, sandboxID: metadata.SessionID,
		containerID: metadata.ContainerID, connection: &stored.Record, cancel: cancel,
		flow: codexLoginFlowReadModel(metadata),
	}
	s.flows[state.flow.ID] = state
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.runCodexLogin(ctx, state)
	}()
}

func (s *Service) reconcileCodexClosing(ctx context.Context, ownerID string, stored storedCodexConnection) (failure error) {
	started := time.Now()
	cleanupAttempted := false
	defer func() {
		if cleanupAttempted {
			outcome := "confirmed"
			if failure != nil {
				outcome = "incomplete"
			}
			m := stored.Metadata
			s.connectionObservation(ctx, ownerID+":cleanup", "codex_owner_cleanup", m.Generation+"/"+m.ContainerID+"/"+outcome,
				[]slog.Attr{slog.String("phase", "delete_owner"), slog.String("outcome", outcome), slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("container_id", diagnostics.ID(m.ContainerID)), slog.String("connection_generation", diagnostics.ID(m.Generation)), slog.String("operation_id", diagnostics.ID(m.CloseOperationID)), slog.Int64("manager_generation", m.ManagerGeneration), slog.Int("disposable_volume_count", len(m.DisposableVolumes)), slog.Duration("duration_ms", time.Since(started))}, failure)
		}
	}()
	metadata := normalizeCodexConnection(stored.Metadata)
	current, loadErr := s.connections.load(ctx, ownerID)
	if loadErr != nil {
		return loadErr
	}
	if current.Metadata.Generation != metadata.Generation || current.Metadata.OperationID != metadata.OperationID || current.Metadata.Phase != connectionClosing || current.Metadata.CloseOperationID != metadata.CloseOperationID || !s.ownsCodexManagerGeneration(current.Metadata) || current.Metadata.Revision != stored.Metadata.Revision {
		return errCodexLifecycleChanged
	}

	if metadata.PrivateHome != nil && metadata.PrivateHome.Generation != metadata.Generation {
		return appRuntime.ErrSandboxIdentityMismatch
	}

	// Even explicit Disconnect adopts the legacy home before instance removal;
	// otherwise Docker's anonymous-volume lifetime would orphan private data.
	if metadata.PrivateHome == nil && metadata.ContainerID != "" && metadata.OperationID != "" && metadata.SpecFingerprint != "" && metadata.Image != "" {
		storage, ok := s.runtime.(appRuntime.CodexOwnerStorageRuntime)
		if !ok {
			return appRuntime.ErrRuntimeUpgradeRequired
		}
		home, err := storage.AdoptCodexOwnerHome(ctx, codexOwnerIdentity(metadata), metadata.Generation)
		if err == nil {
			next := metadata
			next.PrivateHome = &home
			if err := retainOwnerVolumes(&next, home.AdoptedFrom); err != nil {
				return err
			}
			return s.commitCodexRecovery(ctx, ownerID, stored, next)
		}
		if !errors.Is(err, appRuntime.ErrSandboxContainerMissing) && !errors.Is(err, appRuntime.ErrCodexOwnerHomeMissing) {
			return err
		}
	}

	if metadata.Recovery != nil && metadata.Recovery.Predecessor.ContainerID != "" {
		if storage, ok := s.runtime.(appRuntime.CodexOwnerStorageRuntime); ok {
			if err := storage.StopCodexOwner(ctx, metadata.Recovery.Predecessor); err != nil {
				return err
			}
		} else {
			return appRuntime.ErrRuntimeUpgradeRequired
		}
		if err := s.finishPredecessorLogin(ctx, ownerID, metadata); err != nil {
			return err
		}
		if err := s.runtime.Delete(ctx, metadata.Recovery.Predecessor); err != nil {
			return err
		}
		if _, err := s.runtime.Inspect(ctx, metadata.Recovery.Predecessor.ContainerID); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			return errors.Join(appRuntime.ErrTerminationUnconfirmed, err)
		}
	}
	if metadata.ContainerID == "" && (metadata.Step == stepCleanupInstaller || metadata.Step == stepRevokeProjection || metadata.Step == stepDeleteOwner) {
		managed, err := s.runtime.ListManaged(ctx)
		if err != nil {
			return err
		}
		var candidate string
		for _, sandbox := range managed {
			if sandbox.SessionID != metadata.SessionID || sandbox.Role != appRuntime.RoleLogin {
				continue
			}
			if candidate != "" && candidate != sandbox.ContainerID {
				return errors.New("multiple Codex owners match closing generation")
			}
			candidate = sandbox.ContainerID
		}
		if candidate == "" {
			if metadata.CloseReason == "confirmed_missing_owner" || metadata.ContainerDispatch == dispatchNotStarted {
				next := metadata
				next.Step = stepClearProjection
				_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
				if err != nil {
					return err
				}
				if outcome != credentials.WriteApplied {
					return errCodexLifecycleChanged
				}
				return nil
			}
			// Absence is not proof that an ambiguous Create had no effect. Keep
			// the durable close intent; a later inventory pass will discover it.
			return nil
		}
		next := metadata
		observed, err := s.runtime.Inspect(ctx, candidate)
		if err != nil {
			return err
		}
		next.ContainerID = candidate
		if err := retainOwnerVolumes(&next, observed); err != nil {
			return err
		}
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil {
			return err
		}
		if outcome != credentials.WriteApplied {
			return errCodexLifecycleChanged
		}
		return nil
	}
	switch metadata.Step {
	case stepCleanupInstaller:
		installerID := metadata.InstallerID
		if installerID == "" {
			managed, err := s.runtime.ListManaged(ctx)
			if err != nil {
				return err
			}
			for _, sandbox := range managed {
				if sandbox.SessionID != metadata.SessionID || sandbox.Role != "tool-installer" {
					continue
				}
				if installerID != "" && installerID != sandbox.ContainerID {
					return errors.New("multiple Codex installers match closing generation")
				}
				installerID = sandbox.ContainerID
			}
		}
		if installerID != "" {
			if err := s.runtime.Delete(ctx, appRuntime.Sandbox{ContainerID: installerID, SessionID: metadata.SessionID, Role: "tool-installer"}); err != nil && !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
				return err
			}
		}
		next := metadata
		next.InstallerID = installerID
		next.Step = stepCleanupLoginTerminal
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil {
			return err
		}
		if outcome != credentials.WriteApplied {
			return errCodexLifecycleChanged
		}
		return nil
	case stepCleanupLoginTerminal:
		if metadata.Incompatibility != nil {
			next := metadata
			next.Step = stepDeleteOwner
			next.Retry.Reason = "projection_revoke_unconfirmed"
			_, outcome, e := s.replaceCodexConnection(ctx, ownerID, stored, next)
			if e != nil {
				return e
			}
			if outcome != credentials.WriteApplied {
				return errCodexLifecycleChanged
			}
			return nil
		}
		if s.loginTerminals != nil && metadata.LoginTransport == codexLoginTransportTerminalV1 && metadata.LoginExecutionID != "" {
			terminateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := s.loginTerminals.TerminateCommand(terminateCtx, ownerID, metadata.LoginExecutionID, metadata.Generation, metadata.CloseOperationID+"-terminal")
			cancel()
			if err != nil && !errors.Is(err, terminal.ErrNotFound) {
				return err
			}
		} else if metadata.LoginExecutionID != "" && metadata.ContainerID != "" {
			appRuntime.CancelManagedExecution(s.agentRuntime, appRuntime.Sandbox{
				ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin,
			}, metadata.LoginExecutionID)
		}
		next := metadata
		next.Step = stepRevokeProjection
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil || outcome != credentials.WriteApplied {
			if err != nil {
				return err
			}
			return errCodexLifecycleChanged
		}
		return nil
	case stepRevokeProjection:
		revokeUnconfirmed := metadata.Incompatibility != nil
		if metadata.ContainerID != "" && metadata.Incompatibility == nil {
			revokeCtx, cancel := context.WithTimeout(ctx, s.revokeTimeout)
			status := s.revokeCodexOwner(revokeCtx, metadata)
			cancel()
			if status != "confirmed" {
				revokeUnconfirmed = true
			}
		}
		next := metadata
		next.Step = stepDeleteOwner
		if revokeUnconfirmed {
			next.Retry.Reason = "projection_revoke_unconfirmed"
		}
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil || outcome != credentials.WriteApplied {
			if err != nil {
				return err
			}
			return errCodexLifecycleChanged
		}
		return nil
	case stepDeleteOwner:
		if metadata.ContainerID != "" {
			// Older records may predate disposable-volume ownership. Persist a
			// fresh exact-container observation before its mounts disappear.
			observed, inspectErr := s.runtime.Inspect(ctx, metadata.ContainerID)
			if inspectErr != nil && !errors.Is(inspectErr, appRuntime.ErrSandboxContainerMissing) {
				return inspectErr
			}
			if inspectErr == nil {
				next := metadata
				if err := retainOwnerVolumes(&next, observed); err != nil {
					return err
				}
				if !slices.Equal(metadata.DisposableVolumes, next.DisposableVolumes) {
					return s.commitCodexRecovery(ctx, ownerID, stored, next)
				}
			}
			expected := codexOwnerIdentity(metadata)
			cleanupAttempted = true
			err := s.runtime.Delete(ctx, expected)
			if err != nil && !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
				return err
			}
		}
		// Remove acceptance is not stop proof: read back the exact immutable ID.
		if metadata.Incompatibility != nil || metadata.CloseReason == closeInterruptedLogin {
			_, e := s.runtime.Inspect(ctx, metadata.ContainerID)
			if !errors.Is(e, appRuntime.ErrSandboxContainerMissing) {
				if e != nil {
					return e
				}
				return appRuntime.ErrTerminationUnconfirmed
			}
			if s.loginTerminals != nil && metadata.LoginExecutionID != "" && metadata.LoginTransport == codexLoginTransportTerminalV1 {
				e = s.loginTerminals.FinishStoppedCommand(ctx, terminal.StoppedLoginCommand{
					OwnerID: ownerID, ID: metadata.LoginExecutionID, Generation: metadata.Generation,
					OperationID: metadata.CloseOperationID + "-terminal", Reason: stoppedCodexLoginReason(metadata),
				})
				if e != nil && !errors.Is(e, terminal.ErrNotFound) {
					return e
				}
			}
		}
		next := metadata
		next.Step = stepClearProjection
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil || outcome != credentials.WriteApplied {
			if err != nil {
				return err
			}
			return errCodexLifecycleChanged
		}
		return nil
	case stepClearProjection:
		if metadata.PrivateHome != nil {
			storage, ok := s.runtime.(appRuntime.CodexOwnerStorageRuntime)
			if !ok {
				return appRuntime.ErrRuntimeUpgradeRequired
			}
			if err := storage.DisposeCodexOwnerHome(ctx, *metadata.PrivateHome); err != nil {
				return err
			}
		}
		if codexProjectionCleanupRequired(metadata) {
			cleaner, ok := s.runtime.(appRuntime.CodexAuthProjectionRuntime)
			image := metadata.Image
			if ok && image == "" {
				return errors.New("auth projection cleanup has no frozen image")
			}
			if ok {
				verifier, supportsVerification := s.runtime.(appRuntime.LocalImageVerifier)
				if !supportsVerification {
					return errors.New("local artifact verification is unavailable")
				}
				if err := verifier.VerifyLocalImage(ctx, metadata.LocalImage); err != nil {
					return err
				}
				if err := cleaner.ClearCodexAuthProjection(ctx, image, metadata.Generation); err != nil {
					return err
				}
			}
		}
		if _, record, err := s.credentials.GetRecord(ctx, ownerID, agents.Codex, "default"); err == nil {
			if _, err := s.credentials.DeleteIfCurrent(ctx, ownerID, record); err != nil {
				return err
			}
		} else if !errors.Is(err, credentials.ErrNotFound) {
			return err
		}
		next := metadata
		next.Step = stepDeleteConnection
		_, outcome, err := s.replaceCodexConnection(ctx, ownerID, stored, next)
		if err != nil || outcome != credentials.WriteApplied {
			if err != nil {
				return err
			}
			return errCodexLifecycleChanged
		}
		return nil
	case stepDeleteConnection:
		deleted, err := s.credentials.DeleteIfCurrent(ctx, ownerID, stored.Record)
		if err != nil {
			return err
		}
		if !deleted {
			return errCodexLifecycleChanged
		}
		s.forgetLimits(ctx, ownerID, agents.Codex)

		s.mu.Lock()
		for _, state := range s.flows {
			if state.ownerID == ownerID && state.authGeneration == metadata.Generation {
				state.cancel()
				if metadata.Incompatibility != nil || (state.cancelRequested && state.flow.Status != "connected") {
					state.flow.Status = "canceled"
					state.completedAt = time.Now().UTC()
				}
			}
		}
		s.mu.Unlock()
		s.notifyWorkspace(ownerID)
		return nil
	default:
		return fmt.Errorf("unsupported Codex close step %q", metadata.Step)
	}
}

// revokeCodexOwner returns confirmed, missing, or unknown. Only the first two
// outcomes permit advancing cleanup.
func (s *Service) revokeCodexOwner(ctx context.Context, metadata codexConnectionMetadata) string {
	sandbox := appRuntime.Sandbox{ContainerID: metadata.ContainerID, SessionID: metadata.SessionID, Role: appRuntime.RoleLogin, RuntimeIncarnation: metadata.RuntimeIncarnation}
	bridge, err := s.agentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) || errors.Is(err, appRuntime.ErrSandboxContainerStopped) {
			return "missing"
		}
		return "unknown"
	}
	defer bridge.Close()
	identity := bridge.Identity()
	requestID := appRuntime.NewRequestID("codex-auth-revoke")
	if err := bridge.Send(ctx, map[string]any{"type": "codex.auth.revoke", "request_id": requestID, "runtime_incarnation": identity.Incarnation, "generation": metadata.Generation}); err != nil {
		return "unknown"
	}
	var response codexOwnerRevokeResponse
	if err := bridge.Receive(ctx, &response); err != nil || response.RequestID != requestID || !response.Revoked {
		return "unknown"
	}
	return "confirmed"
}

// Only a fresh observation of this exact writer can authorize transient cleanup.
// PrivateHome.AdoptedFrom may describe a retired predecessor and is not a fallback.
func retainOwnerVolumes(m *codexConnectionMetadata, observed appRuntime.Sandbox) error {
	if observed.ContainerID != m.ContainerID || observed.SessionID != m.SessionID || observed.Role != appRuntime.RoleLogin ||
		(m.OperationID != "" && observed.OperationID != m.OperationID) ||
		(m.SpecFingerprint != "" && observed.SpecFingerprint != m.SpecFingerprint) ||
		(m.Image != "" && observed.ImageID != m.Image) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	m.DisposableVolumes = append([]appRuntime.DisposableVolume(nil), observed.DisposableVolumes...)
	return nil
}

// confirmCodexToolBinding confirms the stored tool binding before an external
// step that can use its image, also after a restart resumes the step. A
// refusal is permanent and no Docker call follows; an unknown outcome is
// retried and never read as absence.
func (s *Service) confirmCodexToolBinding(ctx context.Context, metadata codexConnectionMetadata) error {
	if metadata.ToolUnit != nil {
		confirmer, ok := s.toolCatalog.(interface {
			ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error)
		})
		if !ok {
			return errors.New("mounted tool confirmation is unavailable")
		}
		allowed, err := confirmer.ConfirmToolUnitUse(ctx, codexUnitMounts(metadata.ToolUnit))
		if err == nil && !allowed {
			err = &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomePermanentFailure, Reason: "codex_tool_unit_released"}
		}
		return err
	}
	confirmer, ok := s.toolCatalog.(artifactUseConfirmer)
	if !ok {
		return errors.New("artifact confirmation is unavailable")
	}
	allowed, err := confirmer.ConfirmArtifactUse(ctx, codexToolRef(metadata))
	if err != nil {
		return err
	}
	if !allowed {
		return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomePermanentFailure, Reason: "codex_tool_artifact_released"}
	}
	return nil
}

func codexUnitMounts(unit *artifact.ToolUnit) []artifact.ToolUnit {
	if unit == nil {
		return nil
	}
	return []artifact.ToolUnit{unit.Clone()}
}

func (s *Service) recordMissingCodexUnit(ctx context.Context, missing *appRuntime.ToolUnitUnavailable) error {
	if recorder, ok := s.toolCatalog.(interface {
		RecordToolUnitLoss(context.Context, artifact.ToolUnit) error
	}); ok {
		return errors.Join(missing, recorder.RecordToolUnitLoss(ctx, missing.Unit))
	}
	return missing
}
