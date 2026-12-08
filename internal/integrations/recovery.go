package integrations

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const recoveryAdopt = "adopt_home"

var errCodexRecoveryPending = errors.New("codex recovery awaits predecessor stop")

type codexOwnerRecovery struct {
	LoginExecutionID string             `json:"login_execution_id,omitempty"`
	LoginTransport   string             `json:"login_transport,omitempty"`
	Predecessor      appRuntime.Sandbox `json:"predecessor"`
	Reason           string             `json:"reason"`
	Step             string             `json:"step"`
	StopConfirmed    bool               `json:"stop_confirmed,omitempty"`
	BlockedReason    string             `json:"blocked_reason,omitempty"`
}

func (s *Service) commitCodexRecovery(ctx context.Context, ownerID string, stored storedCodexConnection, next codexConnectionMetadata) error {
	return s.commitCodexRecoveryUpdate(ctx, ownerID, codexConnectionUpdate{previous: stored, next: next})
}

func (s *Service) commitCodexRecoveryUpdate(ctx context.Context, ownerID string, update codexConnectionUpdate) error {
	if update.previous.Metadata.Generation != update.next.Generation || !s.ownsCodexManagerGeneration(update.previous.Metadata) {
		return errCodexLifecycleChanged
	}
	_, outcome, err := s.writeCodexConnection(ctx, ownerID, update)
	if err != nil {
		return err
	}
	if outcome != credentials.WriteApplied {
		return errCodexLifecycleChanged
	}
	return nil
}

// confirmCodexRecoveryBlock reads back only the first write of a permanent
// block. A later change of authority or revision invalidates that evidence.
func (s *Service) confirmCodexRecoveryBlock(ownerID string, previous, candidate codexConnectionMetadata) (credentials.Record, bool) {
	if previous.Phase != connectionRecovering || previous.Recovery == nil || previous.Recovery.BlockedReason != "" ||
		candidate.Phase != connectionRecovering || candidate.Recovery == nil || candidate.Recovery.BlockedReason == "" ||
		candidate.Generation != previous.Generation || candidate.ManagerGeneration != previous.ManagerGeneration || candidate.OperationID != previous.OperationID ||
		candidate.Revision != previous.Revision+1 || !s.ownsCodexManagerGeneration(candidate) || s.mutationCtx.Err() != nil {
		return credentials.Record{}, false
	}
	// The write may have exhausted its request deadline. The confirmation
	// has its own budget, within the same Manager's lifetime and authority.
	ctx, cancel := context.WithTimeout(s.mutationCtx, 5*time.Second)
	defer cancel()
	current, err := s.connections.load(ctx, ownerID)
	if err != nil || !reflect.DeepEqual(current.Metadata, candidate) {
		return credentials.Record{}, false
	}
	deadline, _ := ctx.Deadline()
	if s.mutationCtx.Err() != nil || ctx.Err() != nil || !time.Now().Before(deadline) {
		return credentials.Record{}, false
	}
	return current.Record, true
}

func (s *Service) recoveryFailure(ctx context.Context, ownerID string, expected storedCodexConnection, reason string, err error) error {
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	current, e := s.connections.load(ctx, ownerID)
	if e != nil {
		return errors.Join(err, e)
	}
	if current.Metadata.Phase != connectionRecovering || current.Metadata.OperationID != expected.Metadata.OperationID || current.Metadata.Generation != expected.Metadata.Generation {
		return errCodexLifecycleChanged
	}
	next := current.Metadata
	recovery := *next.Recovery
	next.Recovery = &recovery
	next.Retry = codexLifecycleRetry(next.Retry.Attempt, reason)
	if errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) || errors.Is(err, appRuntime.ErrUnsupportedRuntime) || errors.Is(err, errCodexOwnerCreateRejected) || errors.Is(err, appRuntime.ErrSandboxContainerMissing) || errors.Is(err, appRuntime.ErrCodexOwnerHomeMissing) || errdefs.IsNotFound(err) || permanentCodexProvisioningError(err) {
		recovery.BlockedReason = reason
	}
	attrs := []slog.Attr{slog.String("operation_id", diagnostics.ID(next.OperationID)), slog.String("connection_generation", diagnostics.ID(next.Generation)), slog.Int64("manager_generation", next.ManagerGeneration), slog.String("stage", string(next.Step)), slog.String("predecessor_container_id", diagnostics.ID(recovery.Predecessor.ContainerID)), slog.String("candidate_container_id", diagnostics.ID(next.ContainerID)), slog.Bool("private_home_preserved", next.PrivateHome != nil), slog.Bool("predecessor_stop_confirmed", recovery.StopConfirmed), slog.String("reason_code", reason), slog.Int("attempt", next.Retry.Attempt), slog.Time("next_attempt_at", next.Retry.NextAttemptAt)}
	s.connectionObservation(ctx, ownerID+":recovery", "codex_owner_recovery", next.OperationID+"/"+string(next.Step)+"/"+reason, attrs, err)
	return s.commitCodexRecoveryUpdate(ctx, ownerID, codexConnectionUpdate{previous: current, next: next, healthFailure: err})
}

// Recovery is part of the existing coordinator, not an interactive login. Every
// external mutation uses the frozen operation/spec and a durable encrypted CAS.
func (s *Service) reconcileCodexRecovery(ctx context.Context, ownerID string, stored storedCodexConnection) error {
	m := stored.Metadata
	if m.Recovery == nil {
		return errCodexLifecycleChanged
	}
	if m.Recovery.BlockedReason != "" || (!m.Retry.NextAttemptAt.IsZero() && time.Now().Before(m.Retry.NextAttemptAt)) {
		return nil
	}
	if m.PrivateHome != nil && m.PrivateHome.Generation != m.Generation {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_identity_mismatch", appRuntime.ErrSandboxIdentityMismatch)
	}
	storage, ok := s.runtime.(appRuntime.CodexOwnerStorageRuntime)
	if !ok {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_unavailable", appRuntime.ErrRuntimeUpgradeRequired)
	}
	if m.Recovery.Step == recoveryAdopt {
		return s.adoptRecoveryHome(ctx, ownerID, stored, storage)
	}
	if m.PrivateHome == nil {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_unavailable", appRuntime.ErrSandboxIdentityMismatch)
	}
	if err := storage.VerifyCodexOwnerHome(ctx, *m.PrivateHome); err != nil {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_unavailable", err)
	}
	if m.Step == stepEnsureContainer && !m.Recovery.StopConfirmed {
		return s.stopRecoveryPredecessor(ctx, ownerID, stored, storage)
	}
	if m.Recovery.StopConfirmed {
		if err := s.finishPredecessorLogin(ctx, ownerID, m); err != nil {
			return err
		}
	}
	return s.provisionRecoveryCandidate(ctx, ownerID, stored)
}

func (s *Service) provisionRecoveryCandidate(ctx context.Context, ownerID string, stored storedCodexConnection) error {
	m := stored.Metadata
	// Provisioning's ordinary bounded RPCs, immutable images and idempotent Docker
	// operations are reused. A deadline leaves the exact durable step for replay.
	attemptCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	state := &flowState{ownerID: ownerID, authGeneration: m.Generation, recoveryOperation: m.OperationID}
	_, _, err := s.provisionCodexOwner(attemptCtx, state)
	if errors.Is(err, errCodexRecoveryPending) || errors.Is(err, errCodexLifecycleChanged) {
		return nil
	}
	if err != nil {
		return s.recoveryFailure(ctx, ownerID, stored, "candidate_preparation_failed", err)
	}
	return s.verifyRecoveredOwner(ctx, ownerID, state, attemptCtx)
}

func (s *Service) verifyRecoveredOwner(ctx context.Context, ownerID string, state *flowState, attemptCtx context.Context) error {
	current, err := s.connections.load(ctx, ownerID)
	if err != nil {
		return err
	}
	m := current.Metadata
	if m.Phase != connectionRecovering || m.OperationID != state.recoveryOperation {
		return errCodexLifecycleChanged
	}
	status := s.requestCodexOwnerStatus(attemptCtx, m, true)
	if status.Reason == "awaiting_login" {
		return s.recoveryFailure(ctx, ownerID, current, "private_credentials_missing", appRuntime.ErrSandboxIdentityMismatch)
	}
	// The authenticated bridge must match the stored incarnation. A genuine
	// provider rejection is preserved; it never authorizes credential deletion.
	if status.State != "connected" && status.State != "reconnect_required" {
		next := m
		next.Health = &codexConnectionHealth{Status: status}
		next.Retry = codexLifecycleRetry(m.Retry.Attempt, "owner_verification_pending")
		return s.commitCodexRecovery(ctx, ownerID, current, next)
	}
	next := m
	next.Phase, next.Step = connectionActive, stepVerifyAndAccept
	next.Health = &codexConnectionHealth{Status: status}
	next.Retry = codexConnectionRetry{}
	if err := s.commitCodexRecovery(ctx, ownerID, current, next); err != nil {
		return err
	}
	s.connectionObservation(ctx, ownerID+":recovery", "codex_owner_recovery", m.OperationID+"/activated", []slog.Attr{slog.String("connection_generation", m.Generation), slog.String("operation_id", m.OperationID), slog.String("container_id", m.ContainerID), slog.String("runtime_incarnation", m.RuntimeIncarnation), slog.String("outcome", "activated"), slog.Bool("private_home_preserved", true), slog.Bool("predecessor_stop_confirmed", true)}, nil)
	return nil
}

func (s *Service) retireCodexPredecessor(ctx context.Context, ownerID string, stored storedCodexConnection) error {
	m := stored.Metadata
	if m.Recovery == nil {
		return nil
	}
	if !s.ownsCodexManagerGeneration(m) || m.Recovery.Predecessor.ContainerID == m.ContainerID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if err := s.runtime.Delete(ctx, m.Recovery.Predecessor); err != nil {
		return err
	}
	_, err := s.runtime.Inspect(ctx, m.Recovery.Predecessor.ContainerID)
	if !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		if err != nil {
			return err
		}
		return appRuntime.ErrTerminationUnconfirmed
	}
	next := m
	next.Recovery = nil
	return s.commitCodexRecovery(ctx, ownerID, stored, next)
}

// Retry only resumes the same authority and operation; a reader never repairs.
func (s *Service) RetryCodexConnection(ctx context.Context, ownerID string) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	for {
		stored, err := s.connections.load(ctx, ownerID)
		if err != nil {
			return err
		}
		next := stored.Metadata
		if next.Phase == connectionRecovering && next.Recovery != nil {
			recovery := *next.Recovery
			recovery.BlockedReason = ""
			next.Recovery = &recovery
			next.Retry.NextAttemptAt = time.Time{}
			if err := s.commitCodexRecovery(ctx, ownerID, stored, next); errors.Is(err, errCodexLifecycleChanged) {
				continue
			} else if err != nil {
				return err
			}
		}
		s.wakeCodexConnectionCoordinator()
		return nil
	}
}

func stoppedCodexLoginReason(m codexConnectionMetadata) terminal.EndReason {
	if m.CloseReason == closeInterruptedLogin {
		return terminal.EndContainerStopped
	}
	return terminal.EndRuntimeIncompatible
}

func (s *Service) finishPredecessorLogin(ctx context.Context, ownerID string, m codexConnectionMetadata) error {
	if s.loginTerminals == nil || m.Recovery == nil || m.Recovery.LoginTransport != codexLoginTransportTerminalV1 || m.Recovery.LoginExecutionID == "" {
		return nil
	}
	err := s.loginTerminals.FinishStoppedCommand(ctx, terminal.StoppedLoginCommand{
		OwnerID: ownerID, ID: m.Recovery.LoginExecutionID, Generation: m.Generation,
		OperationID: m.OperationID + "-predecessor-terminal", Reason: stoppedCodexLoginReason(m),
	})
	if errors.Is(err, terminal.ErrNotFound) {
		return nil
	}
	return err
}

func permanentCodexProvisioningError(err error) bool {
	var fault *appRuntime.ProvisioningFault
	return (errors.As(err, &fault) && (fault.Outcome == appRuntime.OutcomePermanentFailure || fault.Outcome == appRuntime.OutcomeIdentityConflict)) || appRuntime.PermanentProvisioningError(err)
}
