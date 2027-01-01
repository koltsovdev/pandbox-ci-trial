package docker

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"time"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// The shared sandbox pool on cgroupfs with cgroup v2: one parent container
// with a private cgroup namespace and writable cgroups holds the pool limits.
// Its init moves into a control/ leaf and delegates cpu, memory and pids, so
// sandboxes created with CgroupParent=/docker/<parent ID> run below it.
// The parent is started only while no participant runs: Docker cannot start
// it over live children (containerd fails to remove the busy child group).

const (
	// An exec that lands in the root group for a moment makes enabling the
	// controllers fail with EBUSY: retry briefly instead of exiting.
	poolParentScript = `cd /sys/fs/cgroup; mkdir -p control; echo $$ > control/cgroup.procs; i=0; until echo "+cpu +memory +pids" > cgroup.subtree_control; do i=$((i+1)); [ "$i" -lt 10 ]; sleep 1; done; exec sleep infinity`
	poolCheckBudget  = 20 * time.Second
	poolRetryAfter   = 30 * time.Second
	toolPreparation  = appRuntime.PoolToolPreparation
)

type resourcePool struct {
	repository      appRuntime.ResourcePoolRepository
	image           string
	macPhysicalCPUs string
	slice           fs.FS
	// gate serializes checks and changes of the parent; the fields below it
	// belong to its holder. Status has its own lock, so reading it never
	// waits for Docker.
	gate       chan struct{}
	record     appRuntime.ResourcePoolRecord
	verified   string                    // StartedAt of the run whose limits and path were confirmed
	applied    appRuntime.ResourceAmount // limits read back from the parent's current run
	returnedAt time.Time                 // last start of a stopped parent: at most one per pause
	probedAt   time.Time                 // last failed path probe: at most one per pause
	legacy     bool                      // sandboxes from before the pool may still exist
	engine     appRuntime.ResourcePoolEngine
	statusMu   sync.Mutex
	status     appRuntime.ResourcePoolStatus
	confirmed  string // StartedAt of the parent run behind an active status
	// sliceBudget: status.Budget holds the limits read back from the slice,
	// not a plan. No later plan replaces them; only a new confirmation does.
	sliceBudget bool
}

// ConfigureResourcePool enables the pool. image is the trusted sandbox base
// image: the parent needs only its shell and sleep, the path probe also its
// cgroup delegation probe.
func (r *Runtime) ConfigureResourcePool(repository appRuntime.ResourcePoolRepository, image, macPhysicalCPUs string) {
	r.resourcePool = &resourcePool{repository: repository, slice: appRuntime.MountedPoolSlice(), image: image, macPhysicalCPUs: macPhysicalCPUs, gate: make(chan struct{}, 1), legacy: true,
		status: appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolBlocked, Reason: "not_checked"}}
}

// PrepareResourcePool reads the Engine and confirms or creates the parent.
// It never fails Manager readiness: a blocked pool only closes new starts.
func (r *Runtime) PrepareResourcePool(ctx context.Context) appRuntime.ResourcePoolStatus {
	if r.resourcePool == nil {
		return appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolUnavailable, Reason: "not_configured"}
	}
	r.withPoolGate(ctx, func(ctx context.Context) { r.checkPool(ctx, true) })
	return r.ResourcePoolStatus()
}

// ResourcePoolStatus reports the last checked state without changing it.
func (r *Runtime) ResourcePoolStatus() appRuntime.ResourcePoolStatus {
	p := r.resourcePool
	if p == nil {
		return appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolUnavailable, Reason: "not_configured"}
	}
	status, _ := p.snapshot()
	return status
}

// snapshot reads the status and the run it confirmed under one lock.
func (p *resourcePool) snapshot() (appRuntime.ResourcePoolStatus, string) {
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	status := p.status
	status.Affected = slices.Clone(status.Affected)
	return status, p.confirmed
}

func (r *Runtime) withPoolGate(ctx context.Context, check func(context.Context)) bool {
	p := r.resourcePool
	ctx, cancel := context.WithTimeout(ctx, poolCheckBudget)
	defer cancel()
	select {
	case p.gate <- struct{}{}:
		defer func() { <-p.gate }()
		check(ctx)
		return true
	case <-ctx.Done():
		return false
	}
}

// set publishes a checked state. Applied limits are shown only with an
// active state, after every check of the run has passed.
func (p *resourcePool) set(state appRuntime.ResourcePoolState, reason string, affected []string) {
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	p.setLocked(state, reason, affected)
}

func (p *resourcePool) setLocked(state appRuntime.ResourcePoolState, reason string, affected []string) {
	// The same active pool is verified on every admission. Only reconcile
	// existing workspaces on activation or a change of the effective quota.
	if state == appRuntime.ResourcePoolActive && (p.status.Applied == nil ||
		p.status.Applied.NanoCPUs != p.applied.NanoCPUs || p.confirmed != p.verified || p.status.ContainerID != p.record.ContainerID) {
		p.status.CPUUpdatePending = true
	}
	p.status.State, p.status.Reason, p.status.Affected, p.status.ContainerID = state, reason, affected, p.record.ContainerID
	p.status.Applied = nil
	if state == appRuntime.ResourcePoolActive {
		applied := p.applied
		p.status.Applied = &applied
	} else {
		p.verified = ""
	}
	p.confirmed = p.verified
}

func (p *resourcePool) state() appRuntime.ResourcePoolState {
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	return p.status.State
}

// checkPool runs under the gate. The normal path inspects only the parent;
// a startup or blocked pool also rereads the record and the Engine. A pool
// that this Engine cannot hold stays unavailable until the Manager restarts.
func (r *Runtime) checkPool(ctx context.Context, full bool) {
	p := r.resourcePool
	if full || p.state() == appRuntime.ResourcePoolBlocked {
		if !r.reloadPool(ctx) {
			return
		}
	} else if p.state() == appRuntime.ResourcePoolUnavailable {
		return
	}
	budget, unsupported, err := appRuntime.PlanResourcePool(p.engine, r.poolCapacity(ctx))
	parent := appRuntime.ChoosePoolParent(p.engine, p.record, unsupported)
	// The planned budget is shown also while a check blocks the pool. Its
	// applied limits are published only by an active, confirmed status.
	if budget.Capacity.NanoCPUs > 0 {
		p.planBudget(budget)
	}
	switch {
	case parent == appRuntime.PoolParentNone:
		p.set(r.blockedOr(appRuntime.ResourcePoolUnavailable), unsupported, nil)
	case err != nil:
		p.set(appRuntime.ResourcePoolBlocked, "capacity_unknown", nil)
	case parent == appRuntime.PoolParentSlice:
		r.checkPoolSlice(ctx, budget)
	case parent == appRuntime.PoolParentDriverChanged:
		p.set(appRuntime.ResourcePoolBlocked, "pool_driver_changed", nil)
	case p.record.Revision == 0:
		r.createPoolParent(ctx, budget)
	default:
		r.checkPoolParent(ctx, budget)
	}
}

// planBudget publishes the planned budget until a slice is confirmed. Once
// it is, the limits read back from the slice stay published through every
// later plan, also a blocked check, a shortage or a driver change, until a
// new check confirms fresh ones. So no plan is shown next to the slice
// limits or offered to limit corrections. The published budget is replaced,
// never changed in place. A pool parent container never confirms a slice, so
// its plan, from which it is resized, is always published.
func (p *resourcePool) planBudget(budget appRuntime.ResourcePoolBudget) {
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	if !p.sliceBudget {
		p.status.Budget = &budget
	}
}

// activateSlice publishes the budget read back from the slice together with
// its active status, in one step.
func (p *resourcePool) activateSlice(budget appRuntime.ResourcePoolBudget) {
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	p.status.Budget, p.sliceBudget = &budget, true
	p.setLocked(appRuntime.ResourcePoolActive, "", nil)
}

// reloadPool rereads the record and the Engine's cgroup driver and version.
func (r *Runtime) reloadPool(ctx context.Context) bool {
	p := r.resourcePool
	record, err := p.repository.LoadResourcePool(ctx)
	if err != nil {
		p.set(appRuntime.ResourcePoolBlocked, "store_unavailable", nil)
		return false
	}
	p.record = record
	info, err := r.engineInfo(ctx)
	if err != nil {
		p.set(appRuntime.ResourcePoolBlocked, "engine_info_unavailable", nil)
		return false
	}
	p.engine = appRuntime.ResourcePoolEngine{CgroupDriver: info.CgroupDriver, CgroupVersion: info.CgroupVersion,
		SliceMounted: p.slice != nil, OperatingSystem: info.OperatingSystem, MacPhysicalCPUs: p.macPhysicalCPUs}
	return true
}

// blockedOr keeps a pool that was ever created blocked: its sandboxes must
// not run without it. Before that, the previous behaviour stays.
func (r *Runtime) blockedOr(state appRuntime.ResourcePoolState) appRuntime.ResourcePoolState {
	if r.resourcePool.record.Revision > 0 {
		return appRuntime.ResourcePoolBlocked
	}
	return state
}

func (r *Runtime) engineInfo(ctx context.Context) (system.Info, error) {
	engine, ok := r.engine.(resourceEngine)
	if !ok {
		return system.Info{}, errors.New("docker info is unavailable")
	}
	info, err := engine.Info(ctx, client.InfoOptions{})
	return info.Info, err
}

// poolCapacity prefers the sampled Engine capacity and reads Info only when
// no fresh sample exists.
func (r *Runtime) poolCapacity(ctx context.Context) *appRuntime.EngineCapacity {
	if r.workspaceLimits != nil {
		if capacity := r.workspaceLimits.capacity(); capacity != nil {
			return capacity
		}
	}
	info, err := r.engineInfo(ctx)
	if err != nil {
		return nil
	}
	return &appRuntime.EngineCapacity{CPUs: info.NCPU, MemoryBytes: info.MemTotal}
}
