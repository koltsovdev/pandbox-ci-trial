package docker

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/preparationlimits"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const workspaceLimitApplyTimeout = 30 * time.Second

const (
	limitTargetGone     = "gone"
	limitUnconfirmed    = "unconfirmed"
	limitTargetMismatch = "identity_conflict"
	limitQuotaConflict  = "cpu_quota_conflict"
	limitUpdateRejected = "update_rejected"
)

type workspaceLimitManager struct {
	repository appRuntime.WorkspaceLimitsRepository
	capacity   func() *appRuntime.EngineCapacity
	gate       chan struct{}
}

func (r *Runtime) ConfigureWorkspaceLimits(repository appRuntime.WorkspaceLimitsRepository, capacity func() *appRuntime.EngineCapacity) {
	r.workspaceLimits = &workspaceLimitManager{repository: repository, capacity: capacity, gate: make(chan struct{}, 1)}
}

type workspaceLimitMutation struct {
	gate    chan struct{}
	pending <-chan error
}

func (m *workspaceLimitManager) lock(ctx context.Context) (*workspaceLimitMutation, error) {
	select {
	case m.gate <- struct{}{}:
		return &workspaceLimitMutation{gate: m.gate}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *workspaceLimitMutation) unlock() {
	if m.pending == nil {
		<-m.gate
		return
	}
	// A caller can stop waiting while the Engine is still updating. Keep
	// this revision's gate until that already-dispatched call returns.
	go func() {
		<-m.pending
		<-m.gate
	}()
}

func (r *Runtime) WorkspaceLimits(ctx context.Context) (appRuntime.WorkspaceLimitsState, error) {
	state, err := r.workspaceLimitsState(ctx)
	if err == nil {
		state.Pool = r.resourcePoolView(ctx)
	}
	return state, err
}

func (r *Runtime) workspaceLimitsState(ctx context.Context) (appRuntime.WorkspaceLimitsState, error) {
	settings, err := r.workspaceLimits.repository.LoadWorkspaceLimits(ctx)
	return appRuntime.WorkspaceLimitsState{Settings: settings, Capacity: r.workspaceLimits.capacity()}, err
}

func (r *Runtime) SaveWorkspaceLimits(ctx context.Context, expected int64, cpu int, memoryGB int64) (appRuntime.WorkspaceLimitsState, error) {
	return r.changeWorkspaceLimits(ctx, expected, &appRuntime.WorkspaceLimitSettings{CPUPercent: cpu, MemoryGB: memoryGB})
}

func (r *Runtime) ReapplyWorkspaceLimits(ctx context.Context, expected int64) (appRuntime.WorkspaceLimitsState, error) {
	return r.changeWorkspaceLimits(ctx, expected, nil)
}

func (r *Runtime) changeWorkspaceLimits(parent context.Context, expected int64, input *appRuntime.WorkspaceLimitSettings) (appRuntime.WorkspaceLimitsState, error) {
	ctx, cancel := context.WithTimeout(parent, workspaceLimitApplyTimeout)
	defer cancel()
	stop := context.AfterFunc(r.mutationContext(), cancel)
	defer stop()
	m := r.workspaceLimits
	mutation, err := m.lock(ctx)
	if err != nil {
		return appRuntime.WorkspaceLimitsState{}, err
	}
	defer mutation.unlock()
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.WorkspaceLimitsState{}, err
	}
	state, err := r.workspaceLimitsState(ctx)
	if err != nil {
		return state, err
	}
	// Under the pool an older client's save or reapply would bring back
	// saved limits or lower the memory of running workspaces. Refuse it
	// before the revision check, with the record and containers unchanged.
	if r.poolSetsWorkspaceLimits() {
		return state, appRuntime.ErrWorkspaceLimitsAutomatic
	}
	if state.Settings.Revision != expected {
		return state, appRuntime.ErrWorkspaceLimitConflict
	}
	settings := state.Settings
	if input != nil {
		settings, err = appRuntime.NewWorkspaceLimitSettings(expected, input.CPUPercent, input.MemoryGB, state.Capacity)
		if err != nil {
			return state, err
		}
	}
	if settings.Revision == 0 {
		return state, appRuntime.ErrWorkspaceLimitsUnset
	}
	var limits containertypes.Resources
	if err := setWorkspaceResourceLimits(&limits, settings, state.Capacity); err != nil {
		return state, err
	}
	if input != nil {
		matched, err := m.repository.SaveWorkspaceLimitsCAS(ctx, expected, settings)
		if err != nil {
			return state, err
		}
		if !matched {
			return state, appRuntime.ErrWorkspaceLimitConflict
		}
		state.Settings = settings
	}
	state.Apply = r.applyWorkspaceLimits(ctx, mutation, limits)
	state.Pool = r.resourcePoolView(ctx)
	return state, nil
}

func (r *Runtime) applyWorkspaceLimits(ctx context.Context, mutation *workspaceLimitMutation, limits containertypes.Resources) *appRuntime.WorkspaceLimitApplication {
	application := &appRuntime.WorkspaceLimitApplication{}
	sandboxes, err := r.ListManaged(ctx)
	if err != nil {
		application.Code = "inventory_unconfirmed"
		return application
	}
	total := 0
	application.Total = &total
	for _, sandbox := range sandboxes {
		if sandbox.Role != appRuntime.RoleWorkspace {
			continue
		}
		code := r.updateWorkspaceLimits(ctx, mutation, sandbox, limits, false)
		if code == limitTargetGone {
			continue
		}
		total++
		if code == "" {
			application.Applied++
			continue
		}
		if code == limitUnconfirmed {
			application.Unconfirmed++
		} else {
			application.Failed++
		}
		application.Issues = append(application.Issues, appRuntime.WorkspaceLimitIssue{ContainerID: sandbox.ContainerID, Code: code})
	}
	return application
}

func (r *Runtime) inspectWorkspaceLimitTarget(ctx context.Context, sandbox appRuntime.Sandbox) (*containertypes.HostConfig, bool, string) {
	if _, err := hex.DecodeString(sandbox.ContainerID); err != nil || len(sandbox.ContainerID) != 64 || sandbox.Role != appRuntime.RoleWorkspace || sandbox.SessionID == "" {
		return nil, false, limitTargetMismatch
	}
	result, err := r.engine.ContainerInspect(ctx, sandbox.ContainerID, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, false, limitTargetGone
	}
	if err != nil || result.Container.HostConfig == nil || result.Container.Config == nil {
		return nil, false, limitUnconfirmed
	}
	labels := result.Container.Config.Labels
	if result.Container.ID != sandbox.ContainerID || labels[managedLabel] != "true" || labels[installationLabel] != r.installationID ||
		labels[roleLabel] != sandbox.Role || labels[sessionLabel] != sandbox.SessionID {
		return nil, false, limitTargetMismatch
	}
	confirmation := labels[environmentConfirmationLabel] == "true"
	if confirmation && (sandbox.OperationID == "" || sandbox.SpecFingerprint == "" ||
		r.verifyResourceLabels(labels, sandbox.SessionID, workspaceRole, sandbox.OperationID, sandbox.SpecFingerprint) != nil ||
		(sandbox.ImageID != "" && sandbox.ImageID != result.Container.Image)) {
		return nil, false, limitTargetMismatch
	}
	if result.Container.HostConfig.CPUPeriod != 0 || result.Container.HostConfig.CPUQuota != 0 {
		return nil, false, limitQuotaConflict
	}
	return result.Container.HostConfig, confirmation, ""
}

func (r *Runtime) updateWorkspaceLimits(ctx context.Context, mutation *workspaceLimitMutation, sandbox appRuntime.Sandbox, limits containertypes.Resources, onlyIfChanged bool) string {
	if r.checkMutation(ctx) != nil {
		return limitUnconfirmed
	}
	host, confirmation, code := r.inspectWorkspaceLimitTarget(ctx, sandbox)
	if code != "" {
		return code
	}
	// Saves are refused under the pool; one that began just before the pool
	// left unavailable keeps the workspace's CPU. Only admission and the pool
	// reconciler may raise CPU, after confirming placement. A blocked pool
	// must never widen a legacy workspace outside it.
	if r.resourcePool != nil && r.resourcePool.state() != appRuntime.ResourcePoolUnavailable {
		limits.NanoCPUs = host.NanoCPUs
	}
	if confirmation {
		// The owner quota is already bounded by the sampled Engine CPU count.
		capConfirmationWorkspaceLimits(&limits, preparationlimits.MaxNanoCPUs)
	}
	if onlyIfChanged && workspaceResourceLimitsEqual(host, limits) {
		return ""
	}
	return r.dispatchWorkspaceLimits(ctx, mutation, sandbox, limits)
}

func (r *Runtime) dispatchWorkspaceLimits(ctx context.Context, mutation *workspaceLimitMutation, sandbox appRuntime.Sandbox, limits containertypes.Resources) string {
	engine, ok := r.engine.(interface {
		ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error)
	})
	if !ok || r.checkMutation(ctx) != nil {
		return limitUnconfirmed
	}
	done := make(chan error, 1)
	go func() {
		if err := r.checkMutation(ctx); err != nil {
			done <- err
			return
		}
		_, err := engine.ContainerUpdate(r.mutationContext(), sandbox.ContainerID, client.ContainerUpdateOptions{Resources: &limits})
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		mutation.pending = done
		return limitUnconfirmed
	}
	if errdefs.IsNotFound(err) {
		return limitTargetGone
	}
	host, _, code := r.inspectWorkspaceLimitTarget(ctx, sandbox)
	if code != "" {
		return code
	}
	if errdefs.IsConflict(err) || errdefs.IsInvalidArgument(err) || errdefs.IsPermissionDenied(err) || errdefs.IsUnauthorized(err) {
		return limitUpdateRejected
	}
	if err != nil || !workspaceResourceLimitsEqual(host, limits) {
		return limitUnconfirmed
	}
	return ""
}

// setWorkspaceResourceLimits applies saved limits, only without a pool.
func setWorkspaceResourceLimits(resources *containertypes.Resources, settings appRuntime.WorkspaceLimitSettings, capacity *appRuntime.EngineCapacity) error {
	if settings.Revision == 0 {
		return nil
	}
	quota, err := settings.NanoCPUs(capacity)
	if err != nil {
		return err
	}
	resources.NanoCPUs = quota
	resources.Memory = settings.MemoryGB * appRuntime.BytesPerGB
	resources.MemorySwap = resources.Memory
	return nil
}

func capConfirmationWorkspaceLimits(resources *containertypes.Resources, maxNanoCPUs int64) {
	if resources.NanoCPUs == 0 || resources.NanoCPUs > maxNanoCPUs {
		resources.NanoCPUs = maxNanoCPUs
	}
	resources.Memory = min(resources.Memory, preparationlimits.Memory)
	resources.MemorySwap = resources.Memory
}

func (m *workspaceLimitManager) loadWorkspaceResourceLimits(ctx context.Context, resources *containertypes.Resources) (bool, error) {
	settings, err := m.repository.LoadWorkspaceLimits(ctx)
	if err != nil {
		return false, err
	}
	return settings.Revision != 0, setWorkspaceResourceLimits(resources, settings, m.capacity())
}

// newWorkspaceResources sets the limits of a workspace about to be created.
// A confirmed pool sets them for every new workspace from its budget,
// without reading the saved limits; those apply only without a pool.
func (r *Runtime) newWorkspaceResources(ctx context.Context, resources *containertypes.Resources, budget *appRuntime.ResourcePoolBudget) error {
	if budget != nil {
		poolWorkspaceResources(resources, budget)
		return nil
	}
	if r.workspaceLimits == nil {
		return nil
	}
	_, err := r.workspaceLimits.loadWorkspaceResourceLimits(ctx, resources)
	return err
}

func workspaceResourceLimitsEqual(host *containertypes.HostConfig, want containertypes.Resources) bool {
	return host.NanoCPUs == want.NanoCPUs && host.Memory == want.Memory && host.MemorySwap == want.MemorySwap
}

func (r *Runtime) reconcileNewWorkspaceLimits(ctx context.Context, sandbox appRuntime.Sandbox) error {
	m := r.workspaceLimits
	if m == nil || sandbox.Role != appRuntime.RoleWorkspace || sandbox.EverStarted {
		return nil
	}
	// Under the pool the workspace was created with the pool's limits, and
	// no save can race the create: saves are refused. Nothing to correct.
	if r.poolSetsWorkspaceLimits() {
		return nil
	}
	var limits containertypes.Resources
	saved, err := m.loadWorkspaceResourceLimits(ctx, &limits)
	if err != nil || !saved {
		return err
	}
	host, confirmation, code := r.inspectWorkspaceLimitTarget(ctx, sandbox)
	if confirmation {
		capConfirmationWorkspaceLimits(&limits, preparationlimits.MaxNanoCPUs)
	}
	if code == "" && !workspaceResourceLimitsEqual(host, limits) {
		// Only correction waits for the update gate. A later Save that races
		// the matching readback will include this already-created container.
		mutation, err := m.lock(ctx)
		if err != nil {
			return err
		}
		defer mutation.unlock()
		saved, err := m.loadWorkspaceResourceLimits(ctx, &limits)
		if err != nil || !saved {
			return err
		}
		code = r.updateWorkspaceLimits(ctx, mutation, sandbox, limits, true)
	}
	switch code {
	case "":
		return nil
	case limitTargetGone:
		return appRuntime.ErrSandboxContainerMissing
	default:
		return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeUnknown, Reason: "sandbox_limits_" + code, Cause: errors.New("sandbox resource limits could not be confirmed")}
	}
}
