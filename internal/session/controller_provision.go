package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/workspaceinit"
)

func environmentFingerprint(value *environment.Resolution) string {
	if value == nil {
		return ""
	}
	return value.EnvironmentFingerprint
}

func serviceConnectionSettings(services []environment.Service) map[string]string {
	settings := make(map[string]string, len(services))
	for _, service := range services {
		switch service.ID {
		case "mongo":
			settings["MONGO_URL"] = "mongodb://mongo:27017/pandbox"
			if service.MongoMode == "replica_set" {
				settings["MONGO_URL"] += "?replicaSet=rs0"
			}
		case "postgres":
			settings["DATABASE_URL"] = "postgres://pandbox@postgres:5432/pandbox?sslmode=disable"
		case "redis":
			settings["REDIS_URL"] = "redis://redis:6379/0"
		}
	}
	return settings
}

func (c *Controller) advanceProvision(record Record) error {
	lifecycle := record.Lifecycle.Clone()
	op := lifecycle.Provision.OperationID
	if !c.now().UTC().Before(lifecycle.Provision.Deadline) {
		if lifecycle.Provision.Step == StepResolveSpec && lifecycle.Retry.Reason == appRuntime.GitLabRateLimitedReason {
			return c.failGitLabRateLimit(record)
		}
		lifecycle.Retry.Reason = "provisioning_deadline_exceeded"
		record.Lifecycle = lifecycle
		return c.fail(record, op, "Sandbox preparation exceeded its 10 minute deadline")
	}
	// An unanswered mutation is resolved first, also at the services' cutoff:
	// an owned resource is adopted, a foreign one fails the sandbox, and one
	// that cannot be settled keeps the sandbox waiting until its deadline.
	if lifecycle.Provision.UncertainStep != "" && lifecycle.Provision.UncertainStep == lifecycle.Provision.Step {
		return c.resolveUncertainResource(record)
	}
	// Optional services settle on their own: past the services' share of the
	// deadline, or past one service's readiness bound, that service is marked
	// failed and the sandbox goes on.
	if serviceStartStep(lifecycle.Provision.Step) && nextService(lifecycle.Provision.Spec) >= 0 &&
		!c.now().UTC().Before(serviceStartDeadline(lifecycle.Provision)) {
		return c.settleServiceStarts(record)
	}
	if lifecycle.Provision.Step == StepObserveService && !c.now().UTC().Before(lifecycle.Provision.StepStartedAt.Add(serviceReadyBound)) {
		return c.serviceNotReady(record)
	}
	if lifecycle.Provision.Step != StepWorkspaceRecorded && lifecycle.Provision.Step != StepComplete && lifecycle.Provision.Step != StepVerifyPreparation && lifecycle.Provision.Step != StepVerifyRuntime {
		if lifecycle.Provision.DispatchAttempts >= 3 {
			return c.fail(record, op, "Provisioning attempt budget exhausted")
		}
		lifecycle.Provision.DispatchAttempts++
		switch lifecycle.Provision.Step {
		case StepInitialStart:
			lifecycle.Provision.InitialStartSent = true
		case StepEnsureWorkspace, StepEnsureServiceNetwork, StepEnsureServiceVolume, StepEnsureServiceContainer:
			lifecycle.Provision.ResourcesMayExist = true
			lifecycle.Provision.UncertainStep = lifecycle.Provision.Step
		}
		if lifecycle.Provision.UncertainStep != "" {
			next := c.now().UTC()
			lifecycle.NextAttemptAt = &next
		}
		// Persist before dispatch. Lost acknowledgement/conflict means no mutation.
		updated, applied, err := c.commit(record, op, LifecyclePatch{Lifecycle: lifecycle})
		if err != nil || !applied {
			if lifecycle.Provision.UncertainStep != "" {
				proof := ProvisioningNoDispatchProof{
					OperationID: op, Step: lifecycle.Provision.Step,
					Attempt:         lifecycle.Provision.DispatchAttempts,
					OwnerGeneration: c.generation, ProvenAt: c.now().UTC(),
				}
				c.rememberNoDispatchProof(record.ID, proof)
				if proven, proofErr := c.resolvePendingNoDispatchProof(record.ID); proofErr != nil {
					return errors.Join(err, proofErr)
				} else if proven {
					return nil
				}
			}
			if err != nil {
				return err
			}
			return errors.New("dispatch marker was not confirmed")
		}
		record = updated
		lifecycle = record.Lifecycle.Clone()
	}
	switch lifecycle.Provision.Step {
	case StepResolveSpec:
		return c.resolveSpec(record)
	case StepEnsureServiceNetwork:
		return c.ensureServiceNetwork(record)
	case StepEnsureServiceImage:
		return c.ensureServiceImage(record)
	case StepEnsureServiceVolume:
		return c.ensureServiceVolume(record)
	case StepEnsureServiceContainer:
		return c.ensureServiceContainer(record)
	case StepObserveService:
		return c.observeService(record)
	case StepEnsureDownloadCache:
		return c.ensureProjectCache(record)
	case StepEnsureWorkspace:
		return c.ensureWorkspace(record)
	case StepWorkspaceRecorded:
		lifecycle.Provision.Step = StepInitialStart
		return c.continueNow(record, op, lifecycle)
	case StepInitialStart:
		return c.initialStart(record)
	case StepMaterializeWorkspace:
		return c.materializeWorkspace(record)
	case StepPrepareRepository:
		return c.prepareRepository(record)
	case StepVerifyPreparation:
		return c.verifyPreparation(record)
	case StepVerifyRuntime:
		return c.verifyRuntime(record)
	case StepComplete:
		return nil
	default:
		return c.fail(record, op, "unsupported provisioning step")
	}
}

// ArtifactUseConfirmer confirms a stored root's exact artifact generation
// before the image is used. False means the generation is no longer usable.
type ArtifactUseConfirmer interface {
	ConfirmArtifactUse(context.Context, artifact.Ref) (bool, error)
}

type ToolUnitUseConfirmer interface {
	ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error)
}

type ToolUnitLossRecorder interface {
	RecordToolUnitLoss(context.Context, artifact.ToolUnit) error
}

func (c *Controller) resolveSpec(record Record) error {
	if record.Environment == nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "accepted session has no frozen environment")
	}
	image, tools := record.SandboxImage, append([]Tool(nil), record.Tools...)
	localImage := record.Environment.FrozenSandboxImage()
	workspaceImage := record.Environment.WorkspaceImage
	if record.Environment.Composition != nil {
		workspaceImage = localImage.ImageID
	}
	if image != workspaceImage || image == "" {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "frozen environment image does not match the accepted session")
	}
	// The stored session is the root of its image. Confirm the exact frozen
	// artifact generation before anything uses it; an unknown outcome is
	// retried and never treated as a released image.
	if record.Environment.Composition != nil {
		confirmer, ok := c.repository.(ToolUnitUseConfirmer)
		if !ok {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "tool unit confirmation is unavailable")
		}
		confirmCtx, confirmCancel := c.provisionContext(record, 10*time.Second)
		allowed, confirmErr := confirmer.ConfirmToolUnitUse(confirmCtx, record.Environment.FrozenToolUnits())
		confirmCancel()
		if confirmErr != nil {
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, confirmErr)
		}
		if !allowed {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "a frozen tool unit is no longer available; create the sandbox again")
		}
	} else if confirmer, ok := c.images.(ArtifactUseConfirmer); ok {
		confirmCtx, confirmCancel := c.provisionContext(record, 10*time.Second)
		allowed, confirmErr := confirmer.ConfirmArtifactUse(confirmCtx, artifact.Ref{BuildKey: record.Environment.WorkspaceBuildKey, Generation: record.Environment.ArtifactGeneration, LocalImage: localImage})
		confirmCancel()
		if confirmErr != nil {
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, confirmErr)
		}
		if !allowed {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "the prepared environment image was released; create the sandbox again")
		}
	}
	verifier, ok := c.sandbox.(appRuntime.LocalImageVerifier)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "local artifact verification is unavailable")
	}
	verifyCtx, verifyCancel := c.provisionContext(record, 10*time.Second)
	verifyErr := verifier.VerifyLocalImage(verifyCtx, localImage)
	verifyCancel()
	if verifyErr != nil {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, verifyErr)
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	var err error
	for _, tool := range tools {
		if tool.BundleImage != "" {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "accepted environment contains a per-sandbox tool bundle")
		}
	}
	if verifier, ok := c.sandbox.(appRuntime.ProcessRuntimeImageVerifier); ok {
		if err := verifier.VerifyProcessRuntimeImage(ctx, image); err != nil {
			if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
				return c.fail(record, record.Lifecycle.Provision.OperationID, "configured sandbox image does not provide the current process and terminal protocol runtime")
			}
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, err)
		}
	}
	// Persist an empty BSON array rather than null. The public request permits a
	// tool-less sandbox and the MongoDB contract deliberately models tools as an
	// array whenever the field is present.
	if tools == nil {
		tools = []Tool{}
	}
	nested := requiresNestedSandbox(record.Capabilities, tools)
	runtimeSpec := appRuntime.SandboxSpec{OutputOwnerID: record.OwnerID, SessionID: record.ID, Image: image, LocalImage: localImage, NestedSandbox: nested, AgentRuntime: true, Role: appRuntime.RoleWorkspace}
	if record.Environment != nil && len(record.Environment.Services) != 0 {
		runtimeSpec.NetworkName = "pandbox-" + record.ID + "-services"
		encodedEnvironment, marshalErr := json.Marshal(serviceConnectionSettings(record.Environment.Services))
		if marshalErr != nil {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "cannot freeze service connection settings")
		}
		runtimeSpec.AgentEnvironment = append(runtimeSpec.AgentEnvironment, "PANDBOX_RUNTIME_USER_ENV_JSON="+string(encodedEnvironment))
	}
	if freezer, ok := c.runtime.(appRuntime.ProvisioningSpecFreezer); ok {
		runtimeSpec, err = freezer.FreezeWorkspaceSpec(runtimeSpec)
		if err != nil {
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, err)
		}
	}
	profile := "pandbox-runtime-v1"
	if nested {
		profile += ":nested-sandbox"
	} else {
		profile += ":default-sandbox"
	}
	spec := FrozenProvisionSpec{Version: 1, BaseImage: image, NetworkName: runtimeSpec.NetworkName, Tools: tools, Environment: record.Environment, NestedSandbox: nested, AgentEnvironment: append([]string(nil), runtimeSpec.AgentEnvironment...), SecurityProfile: profile}
	if planner, ok := c.provisioner.(WorkspacePlanner); ok {
		plan, planErr := planner.BuildPreparationPlan(ctx, record)
		if planErr != nil {
			if errors.Is(planErr, ErrPermanentProvisioning) {
				return c.fail(record, record.Lifecycle.Provision.OperationID, planErr.Error())
			}
			var fault *appRuntime.ProvisioningFault
			if errors.As(planErr, &fault) && fault.Reason == appRuntime.GitLabRateLimitedReason {
				return c.waitForGitLab(record, fault)
			}
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepResolveSpec, planErr)
		}
		plan.Version = 1
		plan.OperationID = "prepare-" + record.ID
		plan.ExecutionID = "pandbox-init-" + record.ID
		spec.Preparation = plan
	}
	if record.Environment != nil {
		for _, service := range record.Environment.Services {
			spec.ServiceSteps = append(spec.ServiceSteps, FrozenServiceStep{ID: service.ID})
		}
	}
	var unitRelease string
	if record.Environment.Composition != nil {
		unitRelease = record.Environment.ReleaseID()
	}
	encoded, err := json.Marshal(struct {
		Version                int             `json:"version"`
		BaseImage              string          `json:"base_image"`
		Tools                  []Tool          `json:"tools"`
		NestedSandbox          bool            `json:"nested_sandbox"`
		AgentEnvironment       []string        `json:"agent_environment"`
		SecurityProfile        string          `json:"security_profile"`
		Preparation            PreparationPlan `json:"preparation"`
		EnvironmentFingerprint string          `json:"environment_fingerprint,omitempty"`
		NetworkName            string          `json:"network_name,omitempty"`
		ToolRelease            string          `json:"tool_release,omitempty"`
	}{spec.Version, spec.BaseImage, spec.Tools, spec.NestedSandbox, spec.AgentEnvironment, spec.SecurityProfile, spec.Preparation, environmentFingerprint(record.Environment), spec.NetworkName, unitRelease})
	if err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "cannot freeze provisioning specification")
	}
	digest := sha256.Sum256(encoded)
	spec.DownloadCacheOwner = npmCacheOwner(record)
	if spec.DownloadCacheOwner != "" {
		encoded = append(encoded, []byte("\x00npm-download-owner:"+spec.DownloadCacheOwner)...)
		digest = sha256.Sum256(encoded)
	}
	spec.Fingerprint = hex.EncodeToString(digest[:])
	spec.Preparation.SpecFingerprint = spec.Fingerprint
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec = spec
	lifecycle.Provision.Step = workspaceEnsureStep(spec)
	if len(spec.ServiceSteps) != 0 {
		lifecycle.Provision.Step = StepEnsureServiceNetwork
	}
	record.SandboxImage, record.Tools = image, tools
	now := c.now().UTC()
	lifecycle.NextAttemptAt = &now
	lifecycle.Retry = RetryState{}
	patch := LifecyclePatch{Lifecycle: lifecycle, SandboxImage: &image, Tools: &tools, RepositoryPath: &spec.Preparation.RepositoryPath}
	updated, applied, commitErr := c.commit(record, lifecycle.Provision.OperationID, patch)
	if commitErr != nil {
		return commitErr
	}
	if applied {
		c.Notify(updated.ID)
	}
	return nil
}

func (c *Controller) ensureWorkspace(record Record) error {
	spec := record.Lifecycle.Provision.Spec
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	var localImage artifact.LocalImage
	var units []artifact.ToolUnit
	release := spec.Environment
	if record.Environment != nil && record.Environment.Composition != nil {
		// An older Manager can round-trip the lifecycle without preserving
		// fields it does not understand. The accepted record owns these mounts.
		if release != nil && release.Composition != nil && release.ReleaseID() != record.Environment.ReleaseID() {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "frozen tool mounts do not match the accepted session")
		}
		release = record.Environment
	}
	if release != nil {
		localImage = release.FrozenSandboxImage()
		units = release.FrozenToolUnits()
	}
	r, err := c.runtime.EnsureWorkspace(ctx, appRuntime.WorkspaceSpec{
		SandboxSpec: appRuntime.SandboxSpec{
			OutputOwnerID: record.OwnerID, SessionID: record.ID, Image: spec.BaseImage,
			LocalImage: localImage, NetworkName: spec.NetworkName, NestedSandbox: spec.NestedSandbox,
			ToolUnits:    units,
			AgentRuntime: true, AgentEnvironment: spec.AgentEnvironment,
			CodexAuthProjection: hasTool(spec.Tools, agents.Codex),
			ClaudeAuthOwner:     claudeProjectionOwner(record.OwnerID, spec.Tools),
			DownloadCacheOwner:  spec.DownloadCacheOwner,
		},
		OperationID: record.Lifecycle.Provision.OperationID, SpecFingerprint: spec.Fingerprint,
	})
	var missing *appRuntime.ToolUnitUnavailable
	if errors.As(err, &missing) {
		return c.rejectMissingToolUnit(ctx, record, StepEnsureWorkspace, missing)
	}
	if r.Sandbox.ContainerID != "" && record.ContainerID == "" && (r.Outcome == appRuntime.OutcomeConfirmed || r.Outcome == appRuntime.OutcomeUnknown) {
		id := r.Sandbox.ContainerID
		updated, applied, commitErr := c.commit(record, record.Lifecycle.Provision.OperationID, LifecyclePatch{ContainerID: &id, Lifecycle: record.Lifecycle})
		if commitErr != nil || !applied {
			return commitErr
		}
		record = updated
	}
	if err != nil || r.Outcome == appRuntime.OutcomeUnknown || r.Outcome == appRuntime.OutcomePending || r.Outcome == appRuntime.OutcomeNotDispatched || r.Outcome == appRuntime.OutcomeRejected {
		return c.retryMutation(record, StepEnsureWorkspace, r, err)
	}
	if r.Outcome != appRuntime.OutcomeConfirmed {
		return c.fail(record, record.Lifecycle.Provision.OperationID, r.Reason)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Step = StepWorkspaceRecorded
	lifecycle.Provision.WorkspaceCreated = true
	lifecycle.Provision.UncertainStep = ""
	id := r.Sandbox.ContainerID
	updated, applied, err := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{ContainerID: &id, Lifecycle: immediate(lifecycle, c.now)})
	if applied {
		c.Notify(updated.ID)
	}
	return err
}

func (c *Controller) rejectMissingToolUnit(ctx context.Context, record Record, step LifecycleStep, missing *appRuntime.ToolUnitUnavailable) error {
	op := record.Lifecycle.Provision.OperationID
	recorder, ok := c.repository.(ToolUnitLossRecorder)
	if !ok {
		return c.retry(record, op, step, missing)
	}
	if err := recorder.RecordToolUnitLoss(ctx, missing.Unit); err != nil {
		return c.retry(record, op, step, err)
	}
	return c.fail(record, op, missing.Error())
}

func hasTool(tools []Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func (c *Controller) initialStart(record Record) error {
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	workspace, operation := workspaceIdentity(record), operationIdentity(record, "workspace", "")
	var units []artifact.ToolUnit
	if release := record.Environment; release != nil {
		units = release.FrozenToolUnits()
	}
	r, err := c.runtime.EnsureInitialWorkspaceStart(ctx, workspace, operation)
	if err == nil && r.Outcome == appRuntime.OutcomePermanentFailure {
		if missing := appRuntime.RejectedToolUnit(r.Sandbox, units); missing != nil {
			return c.rejectMissingToolUnit(ctx, record, StepInitialStart, missing)
		}
	}
	if err != nil || r.Outcome == appRuntime.OutcomeUnknown || r.Outcome == appRuntime.OutcomePending {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepInitialStart, err, "sandbox runtime was lost before initial start; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepInitialStart, errors.Join(err, errors.New(r.Reason)))
	}
	if r.Outcome != appRuntime.OutcomeConfirmed {
		return c.fail(record, record.Lifecycle.Provision.OperationID, r.Reason)
	}
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "sandbox runtime agent is unavailable")
	}
	identity, err := appRuntime.ProcessIdentity(ctx, agent, workspace)
	if err != nil {
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(err, &incompatible) {
			return c.retainIncompatible(record, *incompatible)
		}
		if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
			return c.fail(record, record.Lifecycle.Provision.OperationID, "sandbox requires a newer runtime image before starting a new process")
		}
		if confirmedRuntimeLoss(err) {
			if len(units) != 0 {
				observed, observeErr := c.runtime.ObserveWorkspace(ctx, workspace, operation)
				if observeErr == nil && observed.Outcome == appRuntime.OutcomeConfirmed {
					if missing := appRuntime.RejectedToolUnit(observed.Sandbox, units); missing != nil {
						return c.rejectMissingToolUnit(ctx, record, StepInitialStart, missing)
					}
				}
			}
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepInitialStart, err, "sandbox runtime was lost before process profile binding; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepInitialStart, err)
	}
	profile := cloneProcessProfile(*identity.ProcessProfile)
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.InitialStartSent = true
	lifecycle.Provision.InitialStartDone = true
	lifecycle.Provision.Spec.Preparation.TargetIncarnation = identity.Incarnation
	lifecycle.Provision.Spec.Preparation.TargetProfileID = profile.ID
	lifecycle.Provision.Spec.Preparation.TargetProfileDigest = profile.Digest
	lifecycle.Provision.Spec.Preparation.SpecFingerprint = preparationFingerprint(lifecycle.Provision.Spec.Fingerprint, lifecycle.Provision.Spec.Preparation, identity)
	lifecycle.Provision.Step = StepMaterializeWorkspace
	reachable := true
	updated, applied, commitErr := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{
		RuntimeProtocol: &identity.Protocol, RuntimeContract: &identity.Contract,
		RuntimeIncarnation: &identity.Incarnation, RuntimeProfile: &profile,
		RuntimeReachable: &reachable, Lifecycle: immediate(lifecycle, c.now),
	})
	if applied {
		c.Notify(updated.ID)
	}
	return commitErr
}

func (c *Controller) materializeWorkspace(record Record) error {
	if err := validatePreparationBinding(record); err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	if planner, ok := c.provisioner.(WorkspacePlanner); ok {
		materialized, err := planner.MaterializeWorkspace(ctx, record, record.Lifecycle.Provision.Spec.Preparation)
		if err != nil {
			if errors.Is(err, ErrPermanentProvisioning) {
				return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
			}
			if confirmedRuntimeLoss(err) {
				return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepMaterializeWorkspace, err, "sandbox runtime was lost during workspace preparation; automatic replacement is disabled")
			}
			return c.retry(record, record.Lifecycle.Provision.OperationID, StepMaterializeWorkspace, err)
		}
		lifecycle := record.Lifecycle.Clone()
		lifecycle.Provision.Spec.Preparation.GitAccess = materialized.GitAccess
		lifecycle.Provision.Spec.Preparation.GitIdentity = materialized.GitIdentity
		lifecycle.Provision.Step = StepPrepareRepository
		return c.continueNow(record, lifecycle.Provision.OperationID, lifecycle)
	}
	if err := c.provisioner.Prepare(ctx, record); err != nil {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepMaterializeWorkspace, err, "sandbox runtime was lost during workspace preparation; automatic replacement is disabled")
		}
		return c.fail(record, record.Lifecycle.Provision.OperationID, "sandbox workspace preparation failed")
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
	lifecycle.Provision.Step = StepVerifyRuntime
	return c.continueNow(record, lifecycle.Provision.OperationID, lifecycle)
}

func (c *Controller) prepareRepository(record Record) error {
	plan := record.Lifecycle.Provision.Spec.Preparation
	if plan.RepositoryID == "" || plan.CloneURL == "" {
		lifecycle := record.Lifecycle.Clone()
		lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
		lifecycle.Provision.Step = StepVerifyRuntime
		return c.continueNow(record, lifecycle.Provision.OperationID, lifecycle)
	}
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "sandbox runtime agent is unavailable")
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	sandbox := workspaceIdentity(record)
	if err := validatePreparationBinding(record); err != nil {
		return c.fail(record, record.Lifecycle.Provision.OperationID, err.Error())
	}
	sandbox.RuntimeIncarnation = plan.TargetIncarnation
	request := appRuntime.RunRequest{Argv: []string{"/opt/pandbox/runtime/bin/pandbox-workspace-init", "-workspace", "/workspace", "-operation", plan.OperationID, "-fingerprint", plan.SpecFingerprint, "-url", plan.CloneURL, "-branch", plan.DefaultBranch}, WorkingDir: "/workspace", Environment: []string{"GIT_TERMINAL_PROMPT=0"}, Timeout: min(2*time.Minute, record.Lifecycle.Provision.Deadline.Sub(c.now().UTC())), ProcessMode: "initializer"}
	if _, err := appRuntime.EnsureManagedExecution(ctx, agent, sandbox, plan.ExecutionID, plan.SpecFingerprint, request); err != nil {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepPrepareRepository, err, "sandbox runtime was lost during repository initialization; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepPrepareRepository, err)
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Step = StepVerifyPreparation
	return c.continueNow(record, lifecycle.Provision.OperationID, lifecycle)
}

func (c *Controller) verifyPreparation(record Record) error {
	plan := record.Lifecycle.Provision.Spec.Preparation
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "sandbox runtime agent is unavailable")
	}
	sandbox := workspaceIdentity(record)
	sandbox.RuntimeIncarnation = plan.TargetIncarnation
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	execution, err := appRuntime.InspectManagedExecution(ctx, agent, sandbox, plan.ExecutionID)
	if err != nil {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepVerifyPreparation, err, "sandbox runtime was lost while verifying repository initialization; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepVerifyPreparation, err)
	}
	if runtimeExecutionActive(execution.Status) {
		lifecycle := record.Lifecycle.Clone()
		next := c.now().UTC().Add(time.Second)
		lifecycle.NextAttemptAt = &next
		_, _, err := c.commit(record, lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: lifecycle})
		return err
	}
	if execution.Status != "succeeded" || execution.ExitCode == nil || *execution.ExitCode != 0 {
		failure := workspaceinit.ClassifyFailure(execution.Reason, execution.ExitCode)
		return c.failWithCode(record, record.Lifecycle.Provision.OperationID, failure.Message, failure.Code)
	}
	reader, ok := c.sandbox.(appRuntime.FileReader)
	if !ok {
		return c.fail(record, record.Lifecycle.Provision.OperationID, "preparation receipt cannot be verified")
	}
	data, err := reader.ReadFile(ctx, sandbox, "/workspace/repo/.git/pandbox-provisioning.json", 64<<10)
	if err != nil {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepVerifyPreparation, err, "sandbox runtime was lost while verifying repository state; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepVerifyPreparation, err)
	}
	var receipt struct {
		OperationID     string `json:"operation_id"`
		SpecFingerprint string `json:"spec_fingerprint"`
		Commit          string `json:"commit"`
	}
	if json.Unmarshal(data, &receipt) != nil || receipt.OperationID != plan.OperationID || receipt.SpecFingerprint != plan.SpecFingerprint {
		return c.failWithCode(record, record.Lifecycle.Provision.OperationID, "The repository initialization record does not match this sandbox.", "repository_receipt_mismatch")
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
	lifecycle.Provision.Spec.Preparation.Commit = receipt.Commit
	lifecycle.Provision.Step = StepVerifyRuntime
	return c.continueNow(record, lifecycle.Provision.OperationID, lifecycle)
}

func confirmedRuntimeLoss(err error) bool {
	return errors.Is(err, appRuntime.ErrSandboxContainerMissing) ||
		errors.Is(err, appRuntime.ErrSandboxContainerStopped) ||
		errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) ||
		appRuntime.IsAgentError(err, "stale_runtime")
}

func (c *Controller) verifyRuntime(record Record) error {
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		lifecycle := record.Lifecycle.Clone()
		lifecycle.Provision.Step = StepComplete
		next := c.now().UTC().Add(10 * time.Second)
		lifecycle.NextAttemptAt = &next
		status := StateReady
		firstReady := c.now().UTC()
		cleanup := false
		patch := LifecyclePatch{Status: &status, CleanupPending: &cleanup, Lifecycle: lifecycle}
		if record.FirstReadyAt == nil {
			patch.FirstReadyAt = &firstReady
		}
		_, _, err := c.commit(record, lifecycle.Provision.OperationID, patch)
		return err
	}
	ctx, cancel := c.provisionContext(record, 10*time.Second)
	defer cancel()
	bridge, err := agent.OpenAgent(ctx, workspaceIdentity(record))
	if err != nil {
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(err, &incompatible) {
			return c.retainIncompatible(record, *incompatible)
		}
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepVerifyRuntime, err, "sandbox runtime was lost before readiness; automatic replacement is disabled")
		}
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepVerifyRuntime, err)
	}
	identity := bridge.Identity()
	if err := bridge.Close(); err != nil {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepVerifyRuntime, err)
	}
	if identity.Incarnation != record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation || identity.ProcessProfile == nil || record.RuntimeProfile == nil ||
		identity.ProcessProfile.ID != record.RuntimeProfile.ID || identity.ProcessProfile.Digest != record.RuntimeProfile.Digest {
		return c.runtimeLost(record, record.Lifecycle.Provision.OperationID, StepVerifyRuntime, appRuntime.ErrSandboxIdentityMismatch, "sandbox process profile identity changed before readiness; automatic replacement is disabled")
	}
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Step = StepComplete
	next := c.now().UTC().Add(10 * time.Second)
	if lifecycle.ProjectPreparation != nil && c.started.Load() {
		next = c.now().UTC()
	}
	lifecycle.NextAttemptAt = &next
	lifecycle.Retry = RetryState{}
	lifecycle.ResourcesRecoveredGeneration = c.generation
	status := StateReady
	firstReady := c.now().UTC()
	reachable := true
	empty := ""
	cleanup := false
	recoveredRecord := record
	recoveredRecord.Status = status
	recoveredRecord.Failure = empty
	recoveredRecord.CleanupPending = cleanup
	recoveredRecord.RuntimeProtocol = identity.Protocol
	recoveredRecord.RuntimeContract = identity.Contract
	recoveredRecord.RuntimeIncarnation = identity.Incarnation
	recoveredRecord.RuntimeReachable = reachable
	recoveredRecord.Lifecycle = lifecycle
	recoveryCtx, recoveryCancel := c.provisionContext(record, 10*time.Second)
	defer recoveryCancel()
	if err := c.recoverResources(recoveryCtx, recoveredRecord); err != nil {
		return c.retry(record, record.Lifecycle.Provision.OperationID, StepVerifyRuntime, err)
	}
	patch := LifecyclePatch{Status: &status, Failure: &empty, CleanupPending: &cleanup, RuntimeProtocol: &identity.Protocol, RuntimeContract: &identity.Contract, RuntimeIncarnation: &identity.Incarnation, RuntimeReachable: &reachable, Lifecycle: lifecycle}
	if record.FirstReadyAt == nil {
		patch.FirstReadyAt = &firstReady
	}
	_, _, err = c.commit(record, lifecycle.Provision.OperationID, patch)
	return err
}

func cloneProcessProfile(profile appRuntime.ProcessProfile) appRuntime.ProcessProfile {
	// Keep an explicitly empty group list as an empty BSON array. Appending to
	// a nil slice turns [] into nil, which MongoDB encodes as null and rejects
	// against the process-profile schema.
	if profile.Groups != nil {
		profile.Groups = append([]uint32{}, profile.Groups...)
	}
	return profile
}

func validatePreparationBinding(record Record) error {
	plan := record.Lifecycle.Provision.Spec.Preparation
	if plan.TargetIncarnation == "" || plan.TargetProfileID == "" || plan.TargetProfileDigest == "" ||
		record.RuntimeIncarnation != plan.TargetIncarnation || record.RuntimeProfile == nil || record.RuntimeProfile.ID != plan.TargetProfileID ||
		record.RuntimeProfile.Digest != plan.TargetProfileDigest || record.RuntimeProfile.Home == "" {
		return errors.New("sandbox process profile binding is missing or inconsistent")
	}
	return nil
}

func preparationFingerprint(provisionFingerprint string, plan PreparationPlan, identity appRuntime.AgentIdentity) string {
	payload := struct {
		ProvisionFingerprint string `json:"provision_fingerprint"`
		OperationID          string `json:"operation_id"`
		ExecutionID          string `json:"execution_id"`
		RepositoryID         string `json:"repository_id"`
		CloneURL             string `json:"clone_url"`
		DefaultBranch        string `json:"default_branch"`
		RuntimeIncarnation   string `json:"runtime_incarnation"`
		ProfileID            string `json:"profile_id"`
		ProfileDigest        string `json:"profile_digest"`
	}{provisionFingerprint, plan.OperationID, plan.ExecutionID, plan.RepositoryID, plan.CloneURL, plan.DefaultBranch, identity.Incarnation, identity.ProcessProfile.ID, identity.ProcessProfile.Digest}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (c *Controller) observe(record Record) error {
	if record.Status == StateDeleted || (record.Lifecycle.NextAttemptAt == nil && record.ContainerID == "") {
		return nil
	}
	if record.ContainerID == "" {
		return c.runtimeLost(record, "", StepObserveReady, appRuntime.ErrSandboxContainerMissing, "sandbox container is missing; automatic replacement is disabled")
	}
	ctx, cancel := context.WithTimeout(diagnostics.WithFailureObserver(c.ctx), 10*time.Second)
	defer cancel()
	sandbox, err := c.sandbox.Inspect(ctx, record.ContainerID)
	if err != nil {
		if confirmedRuntimeLoss(err) {
			return c.runtimeLost(record, "", StepObserveReady, err, "sandbox container is unavailable; automatic replacement is disabled")
		}
		return c.retry(record, "", StepObserveReady, err)
	}
	if !matchesDurableWorkspace(record, sandbox) {
		return c.runtimeLost(record, "", StepObserveReady, appRuntime.ErrSandboxIdentityMismatch, "sandbox identity does not match session")
	}
	if rejected := appRuntime.RuntimeCompatibility(sandbox.RuntimeProtocol, sandbox.RuntimeContract); rejected != nil {
		return c.retainIncompatible(record, *rejected)
	}
	if !sandbox.Running {
		return c.runtimeLost(record, "", StepObserveReady, appRuntime.ErrSandboxContainerStopped, "sandbox container stopped; automatic restart is disabled")
	}
	// A retry of a service that never started is committed on its own: its
	// download can outlast this observation's context, and a later failure
	// of the observation must not lose it.
	record, applied, err := c.retryServiceStarts(record)
	if err != nil || !applied {
		return err
	}
	ctx, cancel = context.WithTimeout(diagnostics.WithFailureObserver(c.ctx), 10*time.Second)
	defer cancel()
	lifecycle := record.Lifecycle.Clone()
	observeAfter := 10 * time.Second
	if record.Status == StateFailed {
		observeAfter = time.Minute
	}
	if slices.ContainsFunc(lifecycle.Provision.Spec.ServiceSteps, retryingService) {
		observeAfter = min(observeAfter, serviceRetryPoll)
	}
	next := c.now().UTC().Add(observeAfter)
	lifecycle.NextAttemptAt = &next
	lifecycle.ResourcesRecoveredGeneration = c.generation
	c.observeServiceHealth(record, &lifecycle)
	reachable := record.RuntimeReachable
	protocol, build, incarnation := record.RuntimeProtocol, record.RuntimeContract, record.RuntimeIncarnation
	if agent, ok := c.sandbox.(appRuntime.AgentRuntime); ok {
		bridge, openErr := agent.OpenAgent(ctx, workspaceIdentity(record))
		if openErr != nil {
			var incompatible *appRuntime.RuntimeIncompatibility
			if errors.As(openErr, &incompatible) {
				return c.retainIncompatible(record, *incompatible)
			}
			if confirmedRuntimeLoss(openErr) {
				return c.runtimeLost(record, "", StepObserveReady, inPlaceLoss(openErr), "sandbox runtime identity changed; automatic replacement is disabled")
			}
			return c.retry(record, "", StepObserveReady, openErr)
		}
		identity := bridge.Identity()
		if closeErr := bridge.Close(); closeErr != nil {
			return c.retry(record, "", StepObserveReady, closeErr)
		}
		protocol, build, incarnation, reachable = identity.Protocol, identity.Contract, identity.Incarnation, true
	}
	recoveredRecord := record
	recoveredRecord.RuntimeProtocol = protocol
	recoveredRecord.RuntimeContract = build
	recoveredRecord.RuntimeIncarnation = incarnation
	recoveredRecord.RuntimeReachable = reachable
	recoveryCtx, recoveryCancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer recoveryCancel()
	if err := c.recoverResources(recoveryCtx, recoveredRecord); err != nil {
		return c.retry(record, "", StepObserveReady, err)
	}
	updated, applied, err := c.commit(record, "", LifecyclePatch{RuntimeProtocol: &protocol, RuntimeContract: &build, RuntimeIncarnation: &incarnation, RuntimeReachable: &reachable, Lifecycle: lifecycle})
	if err != nil || !applied {
		return err
	}
	(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: record.Lifecycle.Provision.OperationID, Step: string(StepObserveReady), Started: time.Now(), Err: nil, Retry: false})
	return c.advanceProject(updated)
}

func matchesDurableWorkspace(record Record, sandbox appRuntime.Sandbox) bool {
	if sandbox.ContainerID != record.ContainerID || sandbox.SessionID != record.ID || sandbox.Role != appRuntime.RoleWorkspace {
		return false
	}
	return sandbox.OperationID == record.Lifecycle.Provision.OperationID &&
		sandbox.SpecFingerprint == record.Lifecycle.Provision.Spec.Fingerprint &&
		sandbox.ImageID == record.Lifecycle.Provision.Spec.BaseImage
}

func (c *Controller) continueNow(record Record, op string, lifecycle Lifecycle) error {
	updated, applied, err := c.commit(record, op, LifecyclePatch{Lifecycle: immediate(lifecycle, c.now)})
	if applied {
		c.Notify(updated.ID)
	}
	return err
}

func immediate(lifecycle Lifecycle, now func() time.Time) Lifecycle {
	value := now().UTC()
	lifecycle.NextAttemptAt = &value
	lifecycle.Retry = RetryState{}
	return lifecycle
}
func workspaceIdentity(record Record) appRuntime.Sandbox {
	identity := record.RuntimeIdentity()
	// Repository initialization pins the runtime incarnation before dispatch.
	// Every later controller RPC, including the final readiness handshake, must
	// address that same durable target rather than adopting a replacement agent.
	if target := record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation; target != "" {
		identity.RuntimeIncarnation = target
	}
	return identity
}
func operationIdentity(record Record, role, step string) appRuntime.OperationIdentity {
	return appRuntime.OperationIdentity{SessionID: record.ID, Role: role, OperationID: record.Lifecycle.Provision.OperationID, StepID: step, ToolIndex: -1, SpecFingerprint: record.Lifecycle.Provision.Spec.Fingerprint, ImageID: record.Lifecycle.Provision.Spec.BaseImage}
}

func claudeProjectionOwner(owner string, tools []Tool) string {
	if hasTool(tools, agents.Claude) {
		return owner
	}
	return ""
}
