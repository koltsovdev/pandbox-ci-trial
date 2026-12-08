package integrations

import (
	"context"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Recovery home adoption and writer retirement each commit one durable phase.
func (s *Service) adoptRecoveryHome(ctx context.Context, ownerID string, stored storedCodexConnection, storage appRuntime.CodexOwnerStorageRuntime) error {
	m := stored.Metadata
	mounted, err := storage.AdoptCodexOwnerHome(ctx, m.Recovery.Predecessor, m.Generation)
	if err != nil {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_adoption_failed", err)
	}
	if mounted.AdoptedFrom.ContainerID != m.Recovery.Predecessor.ContainerID || (m.LocalImage.EngineID != "" && mounted.EngineID != m.LocalImage.EngineID) {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_identity_mismatch", appRuntime.ErrSandboxIdentityMismatch)
	}
	home := m.PrivateHome
	if home == nil {
		home = &mounted
	} else if mounted.EngineID != home.EngineID || mounted.Volume != home.Volume || mounted.CreatedAt != home.CreatedAt {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_identity_mismatch", appRuntime.ErrSandboxIdentityMismatch)
	}

	if err := storage.VerifyCodexOwnerHome(ctx, *home); err != nil {
		return s.recoveryFailure(ctx, ownerID, stored, "private_home_unavailable", err)
	}
	next := m
	recovery := *m.Recovery
	recovery.Step = "prepare_candidate"
	next.Recovery = &recovery
	next.PrivateHome = home
	// Storage ancestry is not the current writer. Always retain the freshly
	// verified instance, including its transient cleanup references.
	recovery.Predecessor = mounted.AdoptedFrom
	next.OperationID = appRuntime.NewRequestID("codex-recovery")
	next.SessionID = appRuntime.NewRequestID("login-recovery")
	next.ContainerID, next.SpecFingerprint, next.RuntimeIncarnation = "", "", ""
	next.DisposableVolumes = nil
	next.ContainerDispatch = dispatchNotStarted
	next.InstallerID, next.InstallerExitCode, next.InstallerCompleted = "", nil, nil
	next.LoginExecutionID, next.LoginFingerprint = "", ""
	next.Step = stepResolveSpec
	return s.commitCodexRecovery(ctx, ownerID, stored, next)

}

func (s *Service) stopRecoveryPredecessor(ctx context.Context, ownerID string, stored storedCodexConnection, storage appRuntime.CodexOwnerStorageRuntime) error {
	m := stored.Metadata
	if err := storage.StopCodexOwner(ctx, m.Recovery.Predecessor); err != nil {
		return s.recoveryFailure(ctx, ownerID, stored, "predecessor_stop_unconfirmed", err)
	}
	next := m
	recovery := *m.Recovery
	recovery.StopConfirmed = true
	recovery.Step = "provision_candidate"
	next.Recovery = &recovery
	next.Retry = codexConnectionRetry{}
	return s.commitCodexRecovery(ctx, ownerID, stored, next)

}
