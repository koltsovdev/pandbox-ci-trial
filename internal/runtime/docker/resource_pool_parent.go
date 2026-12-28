package docker

import (
	"context"
	"errors"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (r *Runtime) poolParentName() string { return "pandbox-" + r.installationID + "-pool" }

func (r *Runtime) poolParentOptions(budget appRuntime.ResourcePoolBudget) client.ContainerCreateOptions {
	init := false
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: appRuntime.ResourcePoolParentRole}
	r.decorateResourceLabels(labels)
	resources := poolResources(budget)
	resources.CgroupParent = appRuntime.ResourcePoolCgroupRoot
	return client.ContainerCreateOptions{
		Name:   r.poolParentName(),
		Config: &containertypes.Config{Image: r.resourcePool.image, User: "root", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-ec", poolParentScript}, Labels: labels},
		HostConfig: &containertypes.HostConfig{
			NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, Init: &init,
			CgroupnsMode:  containertypes.CgroupnsModePrivate,
			SecurityOpt:   []string{"no-new-privileges:true", "writable-cgroups:true"},
			RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled},
			Resources:     resources,
		},
	}
}

func poolResources(budget appRuntime.ResourcePoolBudget) containertypes.Resources {
	return containertypes.Resources{NanoCPUs: budget.Budget.NanoCPUs, CpusetCpus: budget.CPUSet,
		Memory: budget.Budget.MemoryBytes, MemorySwap: budget.Budget.MemoryBytes}
}

// createPoolParent creates the first parent, or a new one when the recorded
// parent is gone and nothing references it, and records it before start.
func (r *Runtime) createPoolParent(ctx context.Context, budget appRuntime.ResourcePoolBudget) {
	p := r.resourcePool
	if r.checkMutation(ctx) != nil {
		p.set(appRuntime.ResourcePoolBlocked, "mutation_unavailable", nil)
		return
	}
	id, ok := r.newPoolParent(ctx, budget)
	if !ok {
		return
	}
	next := appRuntime.ResourcePoolRecord{Revision: p.record.Revision + 1, ContainerID: id}
	if matched, err := p.repository.SaveResourcePoolCAS(ctx, p.record.Revision, next); err != nil || !matched {
		p.set(appRuntime.ResourcePoolBlocked, "parent_record_conflict", nil)
		return
	}
	p.record = next
	r.checkPoolParent(ctx, budget)
}

// newPoolParent adopts this Manager's own parent found by name, after a lost
// reply or record, or creates one when the name is free.
func (r *Runtime) newPoolParent(ctx context.Context, budget appRuntime.ResourcePoolBudget) (string, bool) {
	var reason string
	existing, err := r.engine.ContainerInspect(ctx, r.poolParentName(), client.ContainerInspectOptions{})
	switch {
	case err == nil && r.ownPoolParent(existing, true):
		return existing.Container.ID, true
	case err == nil:
		reason = "parent_name_conflict"
	case !errdefs.IsNotFound(err):
		reason = "parent_unconfirmed"
	default:
		created, err := r.engine.ContainerCreate(ctx, r.poolParentOptions(budget))
		if err == nil {
			return created.ID, true
		}
		reason = "parent_create_failed"
	}
	r.resourcePool.set(appRuntime.ResourcePoolBlocked, reason, nil)
	return "", false
}

// checkPoolParent confirms the recorded parent and its limits, one step per
// state of the parent: removed, stopped or live with another budget; then
// the sandboxes from before the pool and the readback of this run.
func (r *Runtime) checkPoolParent(ctx context.Context, budget appRuntime.ResourcePoolBudget) {
	p := r.resourcePool
	path, err := p.record.CgroupParent()
	if err != nil {
		p.set(appRuntime.ResourcePoolBlocked, "parent_record_invalid", nil)
		return
	}
	inspected, err := r.engine.ContainerInspect(ctx, p.record.ContainerID, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		r.replaceRemovedParent(ctx, path, budget)
		return
	}
	if err != nil || inspected.Container.ID != p.record.ContainerID || inspected.Container.State == nil || !r.ownPoolParent(inspected, false) {
		p.set(appRuntime.ResourcePoolBlocked, "parent_unconfirmed", nil)
		return
	}
	ok := true
	switch {
	case !inspected.Container.State.Running:
		inspected, ok = r.returnStoppedParent(ctx, path, inspected, budget)
	case !poolLimitsEqual(inspected.Container.HostConfig, budget):
		ok = r.applyPoolBudget(ctx, path, inspected.Container.HostConfig, budget)
	}
	if ok && r.legacyClosed(ctx, path) && r.verifyPoolRun(ctx, path, inspected.Container.State.StartedAt, budget) {
		p.set(appRuntime.ResourcePoolActive, "", nil)
	}
}

// replaceRemovedParent creates a new parent unless sandboxes still reference
// the removed one: those block without any bypass or cleanup.
func (r *Runtime) replaceRemovedParent(ctx context.Context, path string, budget appRuntime.ResourcePoolBudget) {
	members, ok := r.poolMembersOrBlock(ctx)
	if !ok {
		return
	}
	if referencing := members.sessions(func(m poolMember) bool { return m.parent == path }); len(referencing) > 0 {
		r.resourcePool.set(appRuntime.ResourcePoolBlocked, "parent_removed", referencing)
		return
	}
	r.createPoolParent(ctx, budget)
}

// returnStoppedParent starts a stopped parent only while nothing runs below
// it, since Docker cannot start it over live child groups and the failure
// cannot be repeated safely, and at most once per pause, on a later request,
// never in a loop. With live sandboxes the pool waits for the owner to close
// them normally.
func (r *Runtime) returnStoppedParent(ctx context.Context, path string, inspected client.ContainerInspectResult, budget appRuntime.ResourcePoolBudget) (client.ContainerInspectResult, bool) {
	p := r.resourcePool
	failed := func(reason string, affected []string) (client.ContainerInspectResult, bool) {
		p.set(appRuntime.ResourcePoolBlocked, reason, affected)
		return inspected, false
	}
	running, ok := r.runningBelow(ctx, path)
	switch {
	case !ok:
		return inspected, false
	case len(running) > 0:
		return failed("parent_stopped", running)
	case time.Since(p.returnedAt) < poolRetryAfter:
		return failed("parent_return_failed", nil)
	}
	if (!poolLimitsEqual(inspected.Container.HostConfig, budget) && r.updatePoolParent(ctx, budget) != nil) || r.checkMutation(ctx) != nil {
		return failed("parent_return_failed", nil)
	}
	p.returnedAt = time.Now()
	if _, err := r.engine.ContainerStart(ctx, p.record.ContainerID, client.ContainerStartOptions{}); err != nil {
		return failed("parent_return_failed", nil)
	}
	started, err := r.engine.ContainerInspect(ctx, p.record.ContainerID, client.ContainerInspectOptions{})
	if err != nil || started.Container.State == nil || !started.Container.State.Running {
		return failed("parent_return_failed", nil)
	}
	return started, true
}

// applyPoolBudget applies a new budget to the live parent. Memory is lowered
// only while no participant runs: between a reading of the usage and the
// write, sandboxes could allocate and be reclaimed or killed. Until the
// budget is read back, nothing new starts.
func (r *Runtime) applyPoolBudget(ctx context.Context, path string, host *containertypes.HostConfig, budget appRuntime.ResourcePoolBudget) bool {
	p := r.resourcePool
	if budget.Budget.MemoryBytes < host.Memory {
		running, ok := r.runningBelow(ctx, path)
		if !ok {
			return false
		}
		if len(running) > 0 {
			p.set(appRuntime.ResourcePoolBlocked, "budget_waits_for_empty_pool", running)
			return false
		}
	}
	if r.updatePoolParent(ctx, budget) != nil {
		p.set(appRuntime.ResourcePoolBlocked, "budget_not_applied", nil)
		return false
	}
	p.verified = ""
	return true
}

func poolLimitsEqual(host *containertypes.HostConfig, budget appRuntime.ResourcePoolBudget) bool {
	want := poolResources(budget)
	return host != nil && host.NanoCPUs == want.NanoCPUs && host.Memory == want.Memory && host.MemorySwap == want.MemorySwap &&
		(want.CpusetCpus == "" || host.CpusetCpus == want.CpusetCpus)
}

func (r *Runtime) updatePoolParent(ctx context.Context, budget appRuntime.ResourcePoolBudget) error {
	engine, ok := r.engine.(interface {
		ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error)
	})
	if !ok {
		return errors.New("docker update API is unavailable")
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	resources := poolResources(budget)
	_, err := engine.ContainerUpdate(ctx, r.resourcePool.record.ContainerID, client.ContainerUpdateOptions{Resources: &resources})
	return err
}
