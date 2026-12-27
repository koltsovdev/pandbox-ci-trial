package docker

import (
	"context"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
)

// poolCPURetryMax caps the wait between failed CPU passes, so a stuck Docker
// Engine is not rescanned and reported every 30 seconds without end.
const poolCPURetryMax = 5 * time.Minute

// RunPoolCPUReconciliation starts after the workspace limits store is attached.
// Keep Docker updates off the admission path. Once all members are confirmed
// the periodic check reads only the in-memory status.
func (r *Runtime) RunPoolCPUReconciliation(ctx context.Context) {
	if r.resourcePool == nil || r.workspaceLimits == nil {
		return
	}
	failures := 0
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if r.reconcilePoolCPU(ctx, failures) {
			failures++
		} else {
			failures = 0
		}
		timer.Reset(poolCPURetryDelay(failures))
	}
}

// poolCPURetryDelay is 30 seconds while idle or after a success, then
// doubles with each consecutive failed pass up to poolCPURetryMax.
func poolCPURetryDelay(failures int) time.Duration {
	delay := poolRetryAfter
	for i := 1; i < failures && delay < poolCPURetryMax; i++ {
		delay *= 2
	}
	return min(delay, poolCPURetryMax)
}

// poolCPUPlan is one pass: the confirmed pool status and run whose CPU
// limit lower quotas are raised to, under the workspace limits mutation.
type poolCPUPlan struct {
	mutation *workspaceLimitMutation
	status   appRuntime.ResourcePoolStatus
	run      string
	failures int // failed passes before this one
}

// reconcilePoolCPU raises lower CPU quotas of confirmed pool members. It
// reports a failed pass: the update was due and is still pending afterwards.
// failures counts the failed passes before this one.
func (r *Runtime) reconcilePoolCPU(parent context.Context, failures int) (failed bool) {
	p := r.resourcePool
	status, run := p.snapshot()
	if status.State != appRuntime.ResourcePoolActive || !status.CPUUpdatePending {
		return false
	}
	defer func() {
		current, _ := p.snapshot()
		failed = parent.Err() == nil && current.State == appRuntime.ResourcePoolActive && current.CPUUpdatePending
	}()
	ctx, cancel := context.WithTimeout(parent, workspaceLimitApplyTimeout)
	defer cancel()
	mutation, err := r.workspaceLimits.lock(ctx)
	if err != nil {
		return
	}
	defer mutation.unlock()
	if r.checkMutation(ctx) != nil || r.confirmPoolView(ctx, status, run).State != appRuntime.ResourcePoolActive {
		return
	}
	plan := poolCPUPlan{mutation: mutation, status: status, run: run, failures: failures}
	rooms, listed := r.poolCPURooms(ctx, plan)
	if !listed || !r.raisePoolCPU(ctx, plan, rooms) {
		return
	}
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	if sameCPUPlan(p.status, p.confirmed, status, run) {
		p.status.CPUUpdatePending = false
	}
	return
}

// poolCPURooms lists the managed sandboxes of this pass.
func (r *Runtime) poolCPURooms(ctx context.Context, plan poolCPUPlan) ([]appRuntime.Sandbox, bool) {
	rooms, err := r.ListManaged(ctx)
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("Could not list sandboxes for shared CPU", "event", "sandbox_cpu_update_pending",
				"reason", "list_failed", "failures", plan.failures+1, "retry_after_ms", poolCPURetryDelay(plan.failures+1).Milliseconds())
		}
		return nil, false
	}
	return rooms, true
}

// raisePoolCPU shares the pool CPU with each workspace, the only containers
// with a CPU quota of their own, and reports whether all of them are
// confirmed. A removed sandbox needs nothing.
func (r *Runtime) raisePoolCPU(ctx context.Context, plan poolCPUPlan, rooms []appRuntime.Sandbox) bool {
	ok := true
	for _, room := range rooms {
		if ctx.Err() != nil {
			return false
		}
		if room.Role != appRuntime.RoleWorkspace {
			continue
		}
		code := r.shareWorkspaceCPU(ctx, plan, room)
		if code != "" && code != limitTargetGone {
			if r.logger != nil {
				r.logger.Warn("Could not confirm shared CPU for sandbox", "event", "sandbox_cpu_update_pending",
					"sandbox_id", room.SessionID, "reason", code, "failures", plan.failures+1,
					"retry_after_ms", poolCPURetryDelay(plan.failures+1).Milliseconds())
			}
			ok = false
		}
	}
	return ok
}

func sameCPUPlan(current appRuntime.ResourcePoolStatus, currentRun string, target appRuntime.ResourcePoolStatus, run string) bool {
	return current.State == appRuntime.ResourcePoolActive && currentRun == run && current.ContainerID == target.ContainerID &&
		current.Applied != nil && target.Applied != nil && current.Applied.NanoCPUs == target.Applied.NanoCPUs
}

// shareWorkspaceCPU raises one workspace below the pool CPU limit to it.
func (r *Runtime) shareWorkspaceCPU(ctx context.Context, plan poolCPUPlan, room appRuntime.Sandbox) string {
	host, code := r.poolCPUTarget(ctx, plan, room)
	if code != "" || host == nil {
		return code
	}
	return r.raiseWorkspaceCPU(ctx, plan, room, host)
}

// poolCPUTarget selects a workspace in the pool whose own quota is below
// the pool limit. It returns no host config when nothing is to be raised.
func (r *Runtime) poolCPUTarget(ctx context.Context, plan poolCPUPlan, room appRuntime.Sandbox) (*containertypes.HostConfig, string) {
	host, confirmation, code := r.inspectWorkspaceLimitTarget(ctx, room)
	if code != "" || confirmation {
		return nil, code
	}
	path := appRuntime.ResourcePoolCgroupRoot + "/" + plan.status.ContainerID
	if r.resourcePool.slice != nil {
		path = appRuntime.PoolSliceName(r.installationID)
	}
	if host.CgroupParent != path {
		return nil, limitTargetMismatch
	}
	// A zero NanoCPUs means no local quota. The parent already limits
	// these rooms and rooms whose old ceiling exceeds the current budget.
	if host.NanoCPUs == 0 || host.NanoCPUs >= plan.status.Applied.NanoCPUs {
		return nil, ""
	}
	return host, ""
}

// raiseWorkspaceCPU applies the pool CPU limit to one selected workspace
// while the plan is still current, keeping its memory settings.
func (r *Runtime) raiseWorkspaceCPU(ctx context.Context, plan poolCPUPlan, room appRuntime.Sandbox, host *containertypes.HostConfig) string {
	if room.Running && r.confirmPoolMemberIn(ctx, plan.status.ContainerID, room.ContainerID) != nil {
		return limitUnconfirmed
	}
	current, currentRun := r.resourcePool.snapshot()
	if !sameCPUPlan(current, currentRun, plan.status, plan.run) {
		return limitUnconfirmed
	}
	// Never apply the repository's memory setting during a CPU upgrade.
	limits := containertypes.Resources{NanoCPUs: plan.status.Applied.NanoCPUs, Memory: host.Memory, MemorySwap: host.MemorySwap}
	code := r.dispatchWorkspaceLimits(ctx, plan.mutation, room, limits)
	// dispatchWorkspaceLimits returns no code only after the Engine reads
	// back the new quota. Log that confirmed raise for checks on a test host.
	if code == "" && r.logger != nil {
		r.logger.Info("Raised sandbox CPU to the shared limit", "event", "sandbox_cpu_raised",
			"sandbox_id", room.SessionID, "container_id", room.ContainerID, "pool_nano_cpus", limits.NanoCPUs)
	}
	return code
}
