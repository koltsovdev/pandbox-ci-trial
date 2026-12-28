package docker

import (
	"context"
	"time"

	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const poolViewBudget = 3 * time.Second

// resourcePoolView reads the pool for the owner: the last checked status,
// the limits a new sandbox gets under it and, while the pool is active,
// its use and where running containers are. Only an active pool has no
// participant outside it, so placement is reported only then. It never
// changes the pool and reads no container one by one; readings that fail
// are left out.
func (r *Runtime) resourcePoolView(ctx context.Context) *appRuntime.ResourcePoolView {
	if r.resourcePool == nil {
		return nil
	}
	status, confirmed := r.resourcePool.snapshot()
	if status.State == appRuntime.ResourcePoolUnavailable {
		return &appRuntime.ResourcePoolView{ResourcePoolStatus: status, Outcome: status.Outcome()}
	}
	ctx, cancel := context.WithTimeout(ctx, poolViewBudget)
	defer cancel()
	status = r.confirmPoolView(ctx, status, confirmed)
	view := &appRuntime.ResourcePoolView{ResourcePoolStatus: status, Outcome: status.Outcome(), Sandbox: poolViewSandbox(status.Budget)}
	if status.State == appRuntime.ResourcePoolActive {
		view.Usage, view.Containers = r.poolViewUsage(ctx, status.ContainerID), r.poolViewCounts(ctx)
	}
	return view
}

// confirmPoolView shows an active pool as not confirmed, without applied
// limits, unless one inspect finds the parent still in the confirmed run.
func (r *Runtime) confirmPoolView(ctx context.Context, status appRuntime.ResourcePoolStatus, confirmed string) appRuntime.ResourcePoolStatus {
	if status.State != appRuntime.ResourcePoolActive {
		return status
	}
	if slice := r.resourcePool.slice; slice != nil {
		if applied, err := appRuntime.ReadPoolSlice(slice, *status.Budget); err != nil || applied != *status.Applied {
			status.State, status.Reason, status.Applied = appRuntime.ResourcePoolBlocked, sliceFailureReason(err), nil
		}
		return status
	}
	inspected, err := r.engine.ContainerInspect(ctx, status.ContainerID, client.ContainerInspectOptions{})
	if err != nil || inspected.Container.ID != status.ContainerID || inspected.Container.State == nil ||
		!inspected.Container.State.Running || inspected.Container.State.StartedAt != confirmed ||
		status.Budget == nil || !poolLimitsEqual(inspected.Container.HostConfig, *status.Budget) {
		status.State, status.Reason, status.Applied = appRuntime.ResourcePoolBlocked, "parent_unconfirmed", nil
	}
	return status
}

// poolViewSandbox is the limit a new sandbox gets under the pool budget,
// whatever limits were saved before the pool.
func poolViewSandbox(budget *appRuntime.ResourcePoolBudget) *appRuntime.ResourceAmount {
	if budget == nil {
		return nil
	}
	amount := appRuntime.DefaultWorkspaceResources(*budget)
	return &amount
}

// poolViewUsage is the parent's current use, which covers every participant.
func (r *Runtime) poolViewUsage(ctx context.Context, parent string) *appRuntime.ResourceAmount {
	if slice := r.resourcePool.slice; slice != nil {
		return appRuntime.PoolSliceUsage(ctx, slice)
	}
	engine, ok := r.engine.(resourceEngine)
	if !ok {
		return nil
	}
	stats, err := readContainerStats(ctx, engine, parent)
	if err != nil {
		return nil
	}
	return &appRuntime.ResourceAmount{NanoCPUs: int64(cpuPercent(stats) * appRuntime.NanoCPUsPerPercent), MemoryBytes: int64(stats.MemoryStats.Usage)}
}

// poolViewCounts counts running containers inside and outside the pool from
// their labels; the parent and its path probe are not counted.
func (r *Runtime) poolViewCounts(ctx context.Context) *appRuntime.ResourcePoolCounts {
	filters := client.Filters{}.Add("label", managedLabel+"=true").Add("label", installationLabel+"="+r.installationID)
	listed, err := r.engine.ContainerList(ctx, client.ContainerListOptions{Filters: filters})
	if err != nil {
		return nil
	}
	counts := &appRuntime.ResourcePoolCounts{}
	for _, item := range listed.Items {
		switch {
		case r.poolParentContainer(item.Labels), item.Labels[roleLabel] == poolProbeRole:
		case !r.poolParticipant(item.Labels):
			counts.Outside++
		case item.Labels[roleLabel] == serviceRole:
			counts.Services++
		case item.Labels[roleLabel] == workspaceRole:
			counts.Sandboxes++
		default:
			counts.Preparation++
		}
	}
	return counts
}
