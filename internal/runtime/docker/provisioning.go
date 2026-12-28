package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func result(outcome appRuntime.ProvisioningOutcome, sandbox appRuntime.Sandbox, reason string) appRuntime.ProvisioningResult {
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox, Reason: reason, ObservedAt: time.Now().UTC()}
}

func notDispatchedResult(err error) (appRuntime.ProvisioningResult, error) {
	reason := appRuntime.ProvisioningReason(err)
	return result(appRuntime.OutcomeNotDispatched, appRuntime.Sandbox{}, reason), notDispatchedFault(err)
}

func rejectedMutationResult(err error) (appRuntime.ProvisioningResult, error) {
	reason := appRuntime.ProvisioningReason(err)
	return result(appRuntime.OutcomeRejected, appRuntime.Sandbox{}, reason), rejectedMutationFault(err)
}

func notDispatchedFault(err error) error {
	return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: appRuntime.ProvisioningReason(err), Cause: err, RetryAfter: mutationRetryAfter(err)}
}

func rejectedMutationFault(err error) error {
	return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeRejected, Reason: appRuntime.ProvisioningReason(err), Cause: err, RetryAfter: mutationRetryAfter(err)}
}

func mutationRetryAfter(err error) time.Duration {
	var fault *appRuntime.ProvisioningFault
	if errors.As(err, &fault) {
		return fault.RetryAfter
	}
	return 0
}

func (r *Runtime) EnsureWorkspace(ctx context.Context, spec appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	spec.Role = appRuntime.RoleWorkspace
	spec.ToolBundles = nil
	return r.EnsureSandbox(ctx, appRuntime.ProvisioningSpec(spec))
}

func (r *Runtime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (value appRuntime.ProvisioningResult, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedResult(err)
	}
	if spec.OperationID == "" || spec.SpecFingerprint == "" {
		return notDispatchedResult(errors.New("workspace operation identity is required"))
	}
	if spec.Image != spec.LocalImage.ImageID {
		return notDispatchedResult(&appRuntime.ProvisioningFault{Reason: "image_identity_mismatch"})
	}
	_, err = r.verifyLocalImage(ctx, spec.LocalImage)
	if err != nil {
		return notDispatchedResult(err)
	}
	spec.ToolBundles = nil
	if spec.PrivateHome != nil {
		if err := r.VerifyCodexOwnerHome(ctx, *spec.PrivateHome); err != nil {
			return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{}, "private_home_unavailable"), err
		}
	}
	if err := spec.SandboxSpec.Validate(); err != nil {
		return notDispatchedResult(err)
	}
	if err := r.verifyToolVolumes(ctx, spec.LocalImage, spec.ToolUnits); err != nil {
		return notDispatchedResult(err)
	}
	if spec.ClaudeAuthOwner != "" {
		if err := r.ensureClaudeAuthVolume(ctx, spec.ClaudeAuthOwner); err != nil {
			return notDispatchedResult(err)
		}
	}
	options, err := buildCreateOptions(spec.SandboxSpec, r.installationID)
	if err != nil {
		return notDispatchedResult(err)
	}
	r.decorateResourceLabels(options.Config.Labels)
	options.Config.Labels[operationLabel] = spec.OperationID
	options.Config.Labels[specFingerprintLabel] = spec.SpecFingerprint
	expected := appRuntime.OperationIdentity{InstallationID: r.installationID, SessionID: spec.SessionID, Role: roleForSpec(spec.SandboxSpec), OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Image}
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedResult(err)
	}
	// A confirmed 404 is the only admission to Create. Existing stable names
	// are read back before dispatch, including retries after a lost response.
	existing, inspectErr := r.Inspect(ctx, options.Name)
	if inspectErr == nil {
		if err := r.verifyCodexHomeMount(ctx, existing.ContainerID, spec.PrivateHome); err != nil {
			return result(appRuntime.OutcomeIdentityConflict, existing, "private_home_identity_mismatch"), err
		}
		return r.confirmCreatedWorkspace(ctx, existing, expected)
	}
	if !errors.Is(inspectErr, appRuntime.ErrSandboxContainerMissing) {
		return notDispatchedResult(inspectErr)
	}
	if spec.DownloadCacheOwner != "" {
		if err := r.verifyDownloadCache(ctx, spec.DownloadCacheOwner); err != nil {
			return notDispatchedResult(err)
		}
	}
	if expected.Role == appRuntime.RoleLogin {
		r.ownerResources(ctx, &options.HostConfig.Resources)
	}
	admission, err := r.admitPoolCreate(ctx, options.Config.Labels)
	if err != nil {
		return notDispatchedResult(err)
	}
	options.HostConfig.CgroupParent = admission.parent
	if expected.Role == appRuntime.RoleWorkspace {
		if err := r.newWorkspaceResources(ctx, &options.HostConfig.Resources, admission.budget); err != nil {
			return notDispatchedResult(err)
		}
	}
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedResult(err)
	}
	created, createErr := r.engine.ContainerCreate(ctx, options)
	if createErr == nil {
		sandbox, inspectErr := r.Inspect(ctx, created.ID)
		if inspectErr != nil {
			return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{ContainerID: created.ID, SessionID: spec.SessionID, Role: expected.Role}, "outcome_unknown"), &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: "outcome_unknown", Cause: inspectErr}
		}
		if err := r.verifyCodexHomeMount(ctx, sandbox.ContainerID, spec.PrivateHome); err != nil {
			return result(appRuntime.OutcomeIdentityConflict, sandbox, "private_home_identity_mismatch"), err
		}
		return r.confirmCreatedWorkspace(ctx, sandbox, expected)
	}
	if errdefs.IsPermissionDenied(createErr) || errdefs.IsUnauthorized(createErr) || errdefs.IsInvalidArgument(createErr) {
		return rejectedMutationResult(createErr)
	}
	// Create is an at-least-once operation. Resolve both lost replies and name
	// conflicts by inspecting the stable resource name; never compensate here.
	sandbox, inspectErr := r.Inspect(ctx, options.Name)
	if inspectErr == nil {
		if err := r.verifyCodexHomeMount(ctx, sandbox.ContainerID, spec.PrivateHome); err != nil {
			return result(appRuntime.OutcomeIdentityConflict, sandbox, "private_home_identity_mismatch"), err
		}
		return r.confirmCreatedWorkspace(ctx, sandbox, expected)
	}
	if errors.Is(inspectErr, appRuntime.ErrSandboxContainerMissing) {
		return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{SessionID: spec.SessionID, Role: expected.Role}, "outcome_unknown"), &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: "outcome_unknown", Cause: createErr}
	}
	return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{SessionID: spec.SessionID, Role: expected.Role}, "outcome_unknown"), &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: "outcome_unknown", Cause: errors.Join(createErr, inspectErr)}
}

func (r *Runtime) confirmCreatedWorkspace(ctx context.Context, sandbox appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	matched := r.matchProvisioned(sandbox, identity)
	if matched.Outcome == appRuntime.OutcomeConfirmed {
		if err := r.reconcileNewWorkspaceLimits(ctx, sandbox); err != nil {
			return result(appRuntime.OutcomeUnknown, sandbox, appRuntime.ProvisioningReason(err)), err
		}
	}
	return matched, nil
}

func (r *Runtime) ObserveWorkspace(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	identity.Role = appRuntime.RoleWorkspace
	return r.ObserveSandbox(ctx, expected, identity)
}

func (r *Runtime) ObserveSandbox(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	if expected.ContainerID == "" {
		expected.ContainerID = "pandbox-" + identity.SessionID
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			return result(appRuntime.OutcomePending, expected, "workspace not found"), nil
		}
		return appRuntime.ProvisioningResult{}, err
	}
	return r.matchProvisioned(sandbox, identity), nil
}

func (r *Runtime) EnsureToolInstaller(ctx context.Context, spec appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.ProvisioningResult{}, err
	}
	if spec.Workspace.ContainerID == "" || spec.OperationID == "" || spec.StepID == "" || spec.SpecFingerprint == "" {
		return appRuntime.ProvisioningResult{}, errors.New("tool installer identity is incomplete")
	}
	if spec.Bundle.Image != spec.Bundle.LocalImage.ImageID {
		return result(appRuntime.OutcomePermanentFailure, appRuntime.Sandbox{}, "image_identity_mismatch"), &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomePermanentFailure, Reason: "image_identity_mismatch"}
	}
	if err := r.VerifyLocalImage(ctx, spec.Bundle.LocalImage); err != nil {
		outcome := appRuntime.OutcomeUnknown
		if appRuntime.PermanentProvisioningError(err) {
			outcome = appRuntime.OutcomePermanentFailure
		}
		return result(outcome, appRuntime.Sandbox{}, appRuntime.ProvisioningReason(err)), err
	}
	options := buildToolInstallerOptions(spec.Workspace.SessionID, spec.Workspace.ContainerID, spec.Index, spec.Bundle, r.installationID)
	r.decorateResourceLabels(options.Config.Labels)
	options.Config.Labels[operationLabel] = spec.OperationID
	options.Config.Labels[stepLabel] = spec.StepID
	options.Config.Labels[specFingerprintLabel] = spec.SpecFingerprint
	identity := appRuntime.OperationIdentity{InstallationID: r.installationID, SessionID: spec.Workspace.SessionID, Role: toolInstallerRole, OperationID: spec.OperationID, StepID: spec.StepID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Bundle.Image}
	admission, err := r.admitPoolCreate(ctx, options.Config.Labels)
	if err != nil {
		return notDispatchedResult(err)
	}
	options.HostConfig.CgroupParent = admission.parent
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.ProvisioningResult{}, err
	}
	created, createErr := r.engine.ContainerCreate(ctx, options)
	containerID := created.ID
	if createErr != nil {
		observed, inspectErr := r.Inspect(ctx, options.Name)
		if inspectErr != nil {
			// The deterministic Docker name is a valid inspect/delete identity.
			// Return it even when both create and inspect replies are ambiguous so
			// the controller can durably retain and clean up a late commit.
			return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{ContainerID: options.Name, SessionID: identity.SessionID, Role: toolInstallerRole}, "installer create outcome unknown"), errors.Join(createErr, inspectErr)
		}
		matched := r.matchProvisioned(observed, identity)
		if matched.Outcome != appRuntime.OutcomeConfirmed {
			return matched, nil
		}
		containerID = observed.ContainerID
	}
	observed, err := r.Inspect(ctx, containerID)
	if err != nil {
		return result(appRuntime.OutcomeUnknown, appRuntime.Sandbox{ContainerID: containerID, SessionID: identity.SessionID, Role: toolInstallerRole}, "installer inspect failed"), err
	}
	matched := r.matchProvisioned(observed, identity)
	if matched.Outcome != appRuntime.OutcomeConfirmed {
		return matched, nil
	}
	if !observed.EverStarted {
		if err := r.checkMutation(ctx); err != nil {
			return appRuntime.ProvisioningResult{}, err
		}
		if err := r.admitPoolStart(ctx, observed.ContainerID); err != nil {
			return notDispatchedResult(err)
		}
		if _, err := r.engine.ContainerStart(ctx, observed.ContainerID, client.ContainerStartOptions{}); err != nil {
			return result(appRuntime.OutcomeUnknown, observed, "installer start outcome unknown"), err
		}
		observed.EverStarted = true
	}
	return result(appRuntime.OutcomeConfirmed, observed, ""), nil
}

func (r *Runtime) FreezeWorkspaceSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	spec.Role = appRuntime.RoleWorkspace
	return r.FreezeProvisioningSpec(spec)
}

func (r *Runtime) FreezeProvisioningSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	r.agentConfigMu.RLock()
	runtimeEnvironment := append([]string(nil), r.agentEnvironment...)
	r.agentConfigMu.RUnlock()
	// The manager-owned environment is part of the frozen runtime profile, while
	// role-specific trusted settings (for example the auth generation) belong to
	// this exact operation. Preserve both; later entries intentionally override
	// an installation default with the operation's immutable value.
	spec.AgentEnvironment = append(runtimeEnvironment, spec.AgentEnvironment...)
	spec.AgentRuntime = true
	if err := spec.Validate(); err != nil {
		return appRuntime.SandboxSpec{}, err
	}
	return spec, nil
}

func (r *Runtime) ObserveToolInstaller(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	if expected.ContainerID == "" && identity.ToolIndex >= 0 && identity.ToolName != "" {
		expected.ContainerID = fmt.Sprintf("pandbox-%s-tool-%02d-%s", identity.SessionID, identity.ToolIndex+1, identity.ToolName)
	}
	observed, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		if errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			return result(appRuntime.OutcomePermanentFailure, expected, "tool_installation_result_lost"), nil
		}
		return appRuntime.ProvisioningResult{}, err
	}
	matched := r.matchProvisioned(observed, identity)
	if matched.Outcome != appRuntime.OutcomeConfirmed {
		return matched, nil
	}
	if observed.Running || !observed.EverStarted {
		return result(appRuntime.OutcomePending, observed, "installer is still running"), nil
	}
	exit := observed.ExitCode
	outcome := appRuntime.OutcomeConfirmed
	reason := ""
	if exit != 0 {
		outcome, reason = appRuntime.OutcomePermanentFailure, fmt.Sprintf("tool installer exited with code %d", exit)
	}
	completed := result(outcome, observed, reason)
	completed.ExitCode = &exit
	return completed, nil
}

func (r *Runtime) RemoveCompletedToolInstaller(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	observed, err := r.ObserveToolInstaller(ctx, expected, identity)
	if err != nil {
		return appRuntime.ProvisioningResult{}, err
	}
	if observed.Outcome == appRuntime.OutcomePermanentFailure && observed.Reason == "tool_installation_result_lost" {
		return result(appRuntime.OutcomeConfirmed, expected, "already removed"), nil
	}
	if observed.Outcome != appRuntime.OutcomeConfirmed || observed.ExitCode == nil || *observed.ExitCode != 0 {
		return observed, nil
	}
	if err := r.removeOwnedContainer(ctx, observed.Sandbox, "durable_tool_result_recorded"); err != nil {
		return result(appRuntime.OutcomeUnknown, observed.Sandbox, "installer removal outcome unknown"), err
	}
	return result(appRuntime.OutcomeConfirmed, observed.Sandbox, ""), nil
}

func (r *Runtime) EnsureInitialWorkspaceStart(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	identity.Role = appRuntime.RoleWorkspace
	return r.EnsureInitialStart(ctx, expected, identity)
}

func (r *Runtime) EnsureInitialStart(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	observedResult, err := r.ObserveSandbox(ctx, expected, identity)
	if err != nil || observedResult.Outcome != appRuntime.OutcomeConfirmed {
		return observedResult, err
	}
	observed := observedResult.Sandbox
	if observed.Running {
		return observedResult, nil
	}
	if observed.EverStarted {
		return result(appRuntime.OutcomePermanentFailure, observed, "workspace stopped after initial start"), nil
	}
	// An uncertain Create can become visible after the save's inventory walk.
	// Recheck the same container before starting it through normal provisioning.
	if err := r.reconcileNewWorkspaceLimits(ctx, observed); err != nil {
		return result(appRuntime.OutcomeUnknown, observed, appRuntime.ProvisioningReason(err)), err
	}
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.ProvisioningResult{}, err
	}
	if err := r.admitPoolStart(ctx, observed.ContainerID); err != nil {
		return notDispatchedResult(err)
	}
	if _, err := r.engine.ContainerStart(ctx, observed.ContainerID, client.ContainerStartOptions{}); err != nil {
		return result(appRuntime.OutcomeUnknown, observed, "workspace start outcome unknown"), err
	}
	observed.Running, observed.EverStarted = true, true
	return result(appRuntime.OutcomeConfirmed, observed, ""), nil
}

func (r *Runtime) matchProvisioned(sandbox appRuntime.Sandbox, identity appRuntime.OperationIdentity) appRuntime.ProvisioningResult {
	if sandbox.SessionID != identity.SessionID || normalizedRole(sandbox.Role) != normalizedRole(identity.Role) || sandbox.OperationID != identity.OperationID || sandbox.SpecFingerprint != identity.SpecFingerprint || (identity.StepID != "" && sandbox.StepID != identity.StepID) || (identity.ImageID != "" && sandbox.ImageID != identity.ImageID) {
		return result(appRuntime.OutcomeIdentityConflict, sandbox, "Docker resource identity does not match durable operation")
	}
	return result(appRuntime.OutcomeConfirmed, sandbox, "")
}

var _ appRuntime.ProvisioningRuntime = (*Runtime)(nil)
var _ appRuntime.ProvisioningSpecFreezer = (*Runtime)(nil)
var _ appRuntime.RoleProvisioningRuntime = (*Runtime)(nil)
var _ appRuntime.RoleProvisioningSpecFreezer = (*Runtime)(nil)
