package integrations

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func codexOwnerIdentity(m codexConnectionMetadata) appRuntime.Sandbox {
	return appRuntime.Sandbox{ContainerID: m.ContainerID, SessionID: m.SessionID, Role: appRuntime.RoleLogin, OperationID: m.OperationID, SpecFingerprint: m.SpecFingerprint, ImageID: m.Image, RuntimeIncarnation: m.RuntimeIncarnation, DisposableVolumes: m.DisposableVolumes}
}
func closingCodexMetadata(m codexConnectionMetadata, reason string) codexConnectionMetadata {
	if m.Phase != connectionClosing {
		m.CloseFromPhase, m.CloseFromStep = m.Phase, m.Step
		m.Phase, m.Step = connectionClosing, stepCleanupInstaller
	}
	m.Closing = true
	m.CloseReason = reason
	if m.CloseOperationID == "" {
		m.CloseOperationID = appRuntime.NewRequestID("codex-disconnect")
	}
	return m
}
func (s *Service) codexOwnerIncompatibility(ctx context.Context, m codexConnectionMetadata) (*appRuntime.RuntimeIncompatibility, error) {
	// Incomplete stored identity cannot authorize automatic destruction.
	if m.OperationID == "" || m.SpecFingerprint == "" || m.Image == "" {
		return nil, nil
	}
	actual, e := s.runtime.Inspect(ctx, m.ContainerID)
	if errors.Is(e, appRuntime.ErrSandboxContainerMissing) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if actual.ContainerID != m.ContainerID || actual.SessionID != m.SessionID || actual.Role != appRuntime.RoleLogin || actual.OperationID != m.OperationID || actual.SpecFingerprint != m.SpecFingerprint || actual.ImageID != m.Image {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	if incompatible := appRuntime.ObserveRuntimeCompatibility(actual.Role, actual.RuntimeProtocol, actual.RuntimeContract, nil).Incompatibility; incompatible != nil {
		return incompatible, nil
	}
	if (m.Phase == connectionAuthorizing || m.Phase == connectionVerifying) && actual.Running {
		bridge, e := s.agentRuntime.OpenAgent(ctx, codexOwnerIdentity(m))
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(e, &incompatible) {
			return incompatible, nil
		}
		if e != nil {
			return nil, e
		}
		_ = bridge.Close()
	}
	return nil, nil
}
func (s *Service) recoverIncompatibleCodexOwner(ctx context.Context, ownerID string, expected storedCodexConnection, reason appRuntime.RuntimeIncompatibility) error {
	if expected.Metadata.OperationID == "" || expected.Metadata.SpecFingerprint == "" || expected.Metadata.Image == "" {
		next := expected.Metadata
		failure := diagnostics.At("owner_recovery_identity", "owner_identity_incomplete", time.Now(), appRuntime.ErrSandboxIdentityMismatch)
		s.connectionObservation(ctx, ownerID+":recovery", "codex_owner_recovery", next.Generation+"/blocked/owner_identity_unconfirmed", []slog.Attr{slog.String("connection_generation", next.Generation), slog.String("container_id", next.ContainerID), slog.Bool("operation_id_missing", next.OperationID == ""), slog.Bool("spec_fingerprint_missing", next.SpecFingerprint == ""), slog.Bool("image_id_missing", next.Image == ""), slog.String("reason_code", "owner_identity_unconfirmed")}, failure)
		next.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "unavailable", Reason: "owner_recovery_blocked", RecoveryReason: "owner_identity_unconfirmed", Generation: next.Generation, InstanceID: next.RuntimeIncarnation}}
		return s.commitCodexRecoveryUpdate(ctx, ownerID, codexConnectionUpdate{previous: expected, next: next, healthFailure: failure})
	}
	lock := s.ownerCommitLock(ownerID)
	lock.Lock()
	defer lock.Unlock()
	current, e := s.connections.load(ctx, ownerID)
	if e != nil {
		return e
	}
	if current.Metadata.Revision != expected.Metadata.Revision || current.Metadata.Phase != expected.Metadata.Phase || current.Metadata.Step != expected.Metadata.Step || current.Metadata.Phase == connectionClosing || current.Metadata.Phase == connectionRecovering || current.Metadata.Generation != expected.Metadata.Generation || current.Metadata.ContainerID != expected.Metadata.ContainerID || current.Metadata.OperationID != expected.Metadata.OperationID || current.Metadata.SpecFingerprint != expected.Metadata.SpecFingerprint || current.Metadata.Image != expected.Metadata.Image || !s.ownsCodexManagerGeneration(current.Metadata) {
		return errCodexLifecycleChanged
	}
	next := current.Metadata
	// Legacy active records predate the explicit acceptance field. Preserve
	// their accepted lifecycle; the replacement still verifies official auth.
	if current.Metadata.Phase == connectionActive {
		next.Acceptance = codexAcceptanceAccepted
	}
	next.Incompatibility = &reason
	predecessor := codexOwnerIdentity(current.Metadata)
	predecessor.RuntimeProtocol, predecessor.RuntimeContract = reason.Protocol, reason.Contract
	next.Recovery = &codexOwnerRecovery{Predecessor: predecessor, Reason: reason.ReasonCode, Step: recoveryAdopt, LoginExecutionID: current.Metadata.LoginExecutionID, LoginTransport: current.Metadata.LoginTransport}
	next.Phase, next.Step = connectionRecovering, stepResolveSpec
	next.Health = nil
	next.Retry = codexConnectionRetry{}

	_, outcome, e := s.replaceCodexConnection(ctx, ownerID, current, next)
	if e != nil {
		return e
	}
	if outcome != credentials.WriteApplied {
		return errCodexLifecycleChanged
	}
	s.mu.Lock()
	for _, flow := range s.flows {
		if flow.ownerID == ownerID && flow.authGeneration == next.Generation {
			flow.cancelRequested = true
			flow.cancel()
		}
	}
	s.mu.Unlock()
	return nil
}
