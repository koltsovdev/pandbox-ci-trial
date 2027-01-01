package docker

import (
	"context"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/preparationlimits"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Give each workspace and service the same relative weight. An omitted
// Docker share can outweigh an explicit 1024 on cgroup v2. This is not a cap.
const sandboxCPUShares = 1024

// poolAdmission is one consistent snapshot taken under the gate: the
// confirmed parent and the budget the participant's own limits must fit.
type poolAdmission struct {
	parent string
	budget *appRuntime.ResourcePoolBudget
}

// admitPoolCreate admits a new participant: an empty parent when the
// installation has no pool. A blocked pool refuses before dispatch.
func (r *Runtime) admitPoolCreate(ctx context.Context, labels map[string]string) (poolAdmission, error) {
	if r.resourcePool == nil || !r.poolParticipant(labels) {
		return poolAdmission{}, nil
	}
	return r.admitPool(ctx)
}

// admitPoolStart checks an existing container before Start or Restart: a
// participant starts only under the confirmed parent it was created under.
// Sandboxes created before the pool are not started under it, nor outside.
func (r *Runtime) admitPoolStart(ctx context.Context, id string) error {
	if r.resourcePool == nil {
		return nil
	}
	inspected, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if inspected.Container.Config == nil || inspected.Container.HostConfig == nil {
		return poolFault(appRuntime.ResourcePoolStatus{Reason: "container_unconfirmed"})
	}
	if !r.poolParticipant(inspected.Container.Config.Labels) {
		return nil
	}
	admission, err := r.admitPool(ctx)
	// Without a pool (an Engine that cannot hold one, never pooled) the
	// container keeps whatever parent its Engine or CI gave it.
	if err == nil && admission.parent != "" && inspected.Container.HostConfig.CgroupParent != admission.parent {
		// Final for this container: it may be closed, never started here.
		err = &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeRejected, Reason: "resource_pool_sandbox_outside_pool", Cause: appRuntime.ErrSandboxOutsidePool}
	}
	return err
}

func (r *Runtime) admitPool(ctx context.Context) (poolAdmission, error) {
	p := r.resourcePool
	if p.state() == appRuntime.ResourcePoolUnavailable {
		return poolAdmission{}, nil
	}
	var admission poolAdmission
	// A check still running elsewhere is temporary, not a blocked pool.
	var err error = &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: "resource_pool_check_busy", RetryAfter: poolRetryAfter}
	r.withPoolGate(ctx, func(ctx context.Context) {
		r.checkPool(ctx, false)
		status := r.ResourcePoolStatus()
		switch status.State {
		case appRuntime.ResourcePoolUnavailable:
			err = nil
		case appRuntime.ResourcePoolActive:
			admission.budget = status.Budget
			admission.parent, err = p.record.CgroupParent()
		default:
			err = poolFault(status)
		}
	})
	return admission, err
}

// poolFault refuses a participant. Only a pool that waits for the owner to
// close the listed sandboxes is final for recovery; any other refusal, such
// as an unreadable store or Engine or a pause between returns, is temporary.
func poolFault(status appRuntime.ResourcePoolStatus) error {
	fault := &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: "resource_pool_" + status.Reason, RetryAfter: poolRetryAfter}
	if len(status.Affected) > 0 {
		fault.Cause = appRuntime.ErrResourcePoolBlocked
	}
	return fault
}

// ownerResources gives login and Codex owner containers, which stay outside
// the pool, the release's preparation envelope, inside the reserve kept for
// containers outside it. It applies on every Engine, also where the pool is
// unavailable, when such a container is created; an existing owner keeps
// its limits and is neither recreated nor lowered.
func (r *Runtime) ownerResources(ctx context.Context, resources *containertypes.Resources) {
	if r.resourcePool == nil {
		return
	}
	resources.Memory, resources.MemorySwap = preparationlimits.Memory, preparationlimits.Memory
	if capacity := r.poolCapacity(ctx); capacity != nil {
		if nanoCPUs, err := preparationlimits.NanoCPUs(capacity.CPUs); err == nil {
			resources.NanoCPUs = nanoCPUs
		}
	}
}

// poolWorkspaceResources gives a new workspace in the pool the pool CPU and
// half the pool memory. Limits saved before the pool change neither: a
// legacy CPU percentage must never strand CPU inside the pool.
func poolWorkspaceResources(resources *containertypes.Resources, budget *appRuntime.ResourcePoolBudget) {
	if budget == nil {
		return
	}
	amount := appRuntime.DefaultWorkspaceResources(*budget)
	resources.NanoCPUs, resources.Memory, resources.MemorySwap = amount.NanoCPUs, amount.MemoryBytes, amount.MemoryBytes
}

// poolSetsWorkspaceLimits: the installation has a pool, active or blocked,
// so the pool and not the saved limits sets the limits of new workspaces.
// Only an Engine that cannot hold a pool applies the saved limits. Blocked,
// including before the first check, is not that Engine.
func (r *Runtime) poolSetsWorkspaceLimits() bool {
	return r.resourcePool != nil && r.resourcePool.state() != appRuntime.ResourcePoolUnavailable
}
